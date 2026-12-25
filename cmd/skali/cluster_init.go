package main

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/Hinkolas/skali/internal/cliprompt"
	"github.com/Hinkolas/skali/internal/clirender"
	"github.com/Hinkolas/skali/internal/installer"
	"github.com/Hinkolas/skali/internal/layout"
)

func newClusterInitCommand() *cobra.Command {
	var registryBackend, configPath, layoutPath, platformPreference, proxyProtocolTrust string
	command := &cobra.Command{
		Use:   "init",
		Short: "Initialize Skali on the joined cluster (run once on a server)",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, args []string) error {
			ctx := command.Context()
			out := os.Stdout

			detected, err := installer.Detect(ctx, runner())
			if err != nil {
				return err
			}
			switch detected.State {
			case installer.StateServer:
			case installer.StateUnmanaged:
				return unmanagedError()
			case installer.StateAgent:
				return fmt.Errorf("init must run on a server node; this host joined as an agent")
			case installer.StateDamaged:
				return fmt.Errorf("this installation is damaged: %s",
					strings.Join(detected.Problems, "; "))
			default:
				return fmt.Errorf("no skali installation on this host (state %s); run install first",
					detected.State)
			}

			var asserted *layout.Layout
			if layoutPath != "" {
				document, err := layout.ParseFile(layoutPath)
				if err != nil {
					return err
				}
				if diagnostics := layout.Validate(document); len(diagnostics) > 0 {
					return diagnostics
				}
				asserted = &document.Layout
			}

			preference := splitPreferenceFlag(platformPreference)
			edgeOverride, err := proxyProtocolFlag(command.Flags().Changed("proxy-protocol-trusted-ips"), proxyProtocolTrust)
			if err != nil {
				return err
			}
			if configPath == "" {
				if !cliprompt.Interactive() {
					return fmt.Errorf("non-interactive run requires --config")
				}
				banner(out)
				reader := bufio.NewReader(os.Stdin)
				return runInteractiveInit(ctx, out, reader, detected.Record, asserted, preference, edgeOverride, registryBackend)
			}

			data, err := os.ReadFile(configPath)
			if err != nil {
				return fmt.Errorf("read %s: %w", configPath, err)
			}
			config, err := installer.ParseInitConfig(data)
			if err != nil {
				return err
			}
			password, err := readHostFile(ctx, config.Admin.PasswordFile)
			if err != nil {
				return fmt.Errorf("read admin password file %s: %w", config.Admin.PasswordFile, err)
			}
			adminPassword := strings.TrimSpace(string(password))
			if adminPassword == "" {
				return fmt.Errorf("admin password file %s is empty", config.Admin.PasswordFile)
			}

			if config.Endpoints.S3 != "" {
				fmt.Fprintln(out, "warning: endpoints.s3 is no longer used and was ignored; declare route.domain on each bucket that needs a public hostname")
			}
			tasks := clirender.NewTasks(out)
			progress := newTaskProgress(tasks)
			opts := installer.InitOptions{
				Endpoints:          installer.Endpoints{API: config.Endpoints.API, Registry: config.Endpoints.Registry},
				TLS:                installer.TLSConfig{IssuerEmail: config.TLS.IssuerEmail, ACMEServer: config.TLS.ACMEServer},
				SkalidImage:        config.Skalid.Image,
				SkalidImageID:      config.Skalid.ImageID,
				Layout:             asserted,
				PlatformPreference: config.PlatformPreference(),
				Edge:               config.Edge,
				Admin: func(context.Context) (string, string, error) {
					return config.Admin.Email, adminPassword, nil
				},
				Progress: progress,
				Out:      out,
			}
			if config.Storage != nil {
				opts.RegistryBackend = config.Storage.Registry
			}
			if command.Flags().Changed("registry-storage") {
				opts.RegistryBackend = registryBackend
			}
			if len(preference) > 0 {
				opts.PlatformPreference = preference
			}
			if edgeOverride != nil {
				opts.Edge = edgeOverride
			}
			if err := installer.ValidateInitOptions(opts); err != nil {
				progress.Abort()
				return err
			}
			if imageTarFlag != "" {
				imageTar, stagedImage, stagedID, err := loadImageTar(ctx, imageTarFlag)
				if err != nil {
					progress.Abort()
					return err
				}
				if stagedImage != config.Skalid.Image {
					progress.Abort()
					return fmt.Errorf("the image tar carries %s but the config names %s",
						stagedImage, config.Skalid.Image)
				}
				if err := importImageTar(ctx, runner(), imageTar, stagedImage, progress); err != nil {
					progress.Abort()
					return err
				}
				opts.SkalidImageID = stagedID
			}
			if err := stageReconciledLayout(ctx, detected.Record, asserted); err != nil {
				progress.Abort()
				return err
			}
			prepared, err := prepareReconciledInit(ctx, detected.Record, progress, opts.RegistryBackend)
			if err != nil {
				progress.Abort()
				return err
			}
			if prepared != nil {
				opts.RegistryNode = prepared.RegistryNode
				opts.RegistryBackend = prepared.RegistryBackend
			}
			result, err := installer.Init(ctx, runner(), detected.Record, opts)
			if err != nil {
				progress.Abort()
				return err
			}
			if err := finishReconciledInit(ctx, prepared); err != nil {
				progress.Abort()
				return err
			}
			progress.Done("")
			printInitReady(out, result)
			return nil
		},
	}
	command.Flags().StringVar(&registryBackend, "registry-storage", "", "managed registry backend at first init (filesystem or s3)")
	command.Flags().StringVar(&configPath, "config", "", "non-interactive init configuration (init.yaml)")
	command.Flags().StringVar(&layoutPath, "layout", "", "cluster-layout document asserting the expected membership")
	command.Flags().StringVar(&platformPreference, "platform-preference", "",
		"ordered build platform preference for mixed-architecture clusters, comma-separated (for example linux/arm64); empty keeps the recorded choice")
	command.Flags().StringVar(&proxyProtocolTrust, "proxy-protocol-trusted-ips", "",
		"addresses (IPs or CIDRs, comma-separated) of a TCP load balancer in front of the edge nodes that sends PROXY protocol headers; none turns it off; omitted keeps the recorded choice")
	return command
}

// proxyProtocolFlag turns --proxy-protocol-trusted-ips into the edge
// override: unset keeps the recorded settings (nil), none turns PROXY
// protocol off, and a list replaces the trusted balancer addresses.
// Validation happens in ValidateInitOptions.
func proxyProtocolFlag(changed bool, value string) (*installer.EdgeConfig, error) {
	if !changed {
		return nil, nil
	}
	value = strings.TrimSpace(value)
	switch value {
	case "":
		return nil, fmt.Errorf("--proxy-protocol-trusted-ips needs addresses, or none to turn PROXY protocol off")
	case "none":
		return &installer.EdgeConfig{}, nil
	}
	var trusted []string
	for part := range strings.SplitSeq(value, ",") {
		if part = strings.TrimSpace(part); part != "" {
			trusted = append(trusted, part)
		}
	}
	return &installer.EdgeConfig{ProxyProtocol: &installer.ProxyProtocolConfig{TrustedIPs: trusted}}, nil
}

// splitPreferenceFlag splits the comma-separated --platform-preference
// value preserving order; validation happens in ValidateInitOptions.
func splitPreferenceFlag(value string) []string {
	var preference []string
	for part := range strings.SplitSeq(value, ",") {
		if part = strings.TrimSpace(part); part != "" {
			preference = append(preference, part)
		}
	}
	return preference
}
