package main

import (
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/Hinkolas/skali/internal/client"
	"github.com/Hinkolas/skali/internal/clirender"
	"github.com/Hinkolas/skali/internal/edge"
)

// newRouteCommand groups the public-route views of one environment: what
// each route serves and whether its domain reaches the installation.
func newRouteCommand() *cobra.Command {
	command := &cobra.Command{
		Use:   "route",
		Short: "List the environment's routes and probe their domains",
		Long: "Routes are the public hostnames of an environment's applications. list\n" +
			"shows each route with its certificate and the reconciler's last verdict\n" +
			"on whether the domain reaches this installation; probe checks the\n" +
			"domains right now, address by address, and asks the reconciler to act\n" +
			"on the result (a domain that arrived triggers a fresh certificate\n" +
			"issuance without waiting for the next pass).",
	}
	var remote, environment string
	command.PersistentFlags().StringVar(&remote, "remote", "",
		"remote to target for this one invocation, ignoring the checkout binding and the current remote")
	command.PersistentFlags().StringVar(&environment, "env", "",
		"environment name (default: the checkout binding)")

	list := &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List the environment's routes with their certificate and edge verdict",
		Args:    cobra.NoArgs,
		RunE: func(command *cobra.Command, args []string) error {
			start, err := os.Getwd()
			if err != nil {
				return err
			}
			target, err := resolveQueryTarget(command.Context(), start, environment, remote)
			if err != nil {
				return err
			}
			status, err := target.api.EnvironmentStatus(command.Context(), target.environmentID)
			if err != nil {
				return err
			}
			out := command.OutOrStdout()
			style := clirender.StyleFor(out)
			printHeader(out, style, headerRow{label: "environment", value: target.environment, note: target.remoteName})
			fmt.Fprintln(out)
			for _, line := range routeListLines(style, status, remoteReadySummary(target.remoteName).Edge) {
				fmt.Fprintln(out, line)
			}
			return nil
		},
	}
	probe := &cobra.Command{
		Use:   "probe",
		Short: "Check right now whether the route domains reach this installation",
		Long: "Resolves every TLS route domain of the environment and asks each address\n" +
			"whether it answers as this installation. The verdicts replace the\n" +
			"reconciler's cached ones: a domain that arrived triggers a fresh\n" +
			"certificate issuance within the next pass, even while cert-manager is\n" +
			"waiting out a failure backoff.",
		Args: cobra.NoArgs,
		RunE: func(command *cobra.Command, args []string) error {
			start, err := os.Getwd()
			if err != nil {
				return err
			}
			target, err := resolveQueryTarget(command.Context(), start, environment, remote)
			if err != nil {
				return err
			}
			probes, err := target.api.ProbeRoutes(command.Context(), target.environmentID)
			if err != nil {
				return err
			}
			out := command.OutOrStdout()
			style := clirender.StyleFor(out)
			printHeader(out, style, headerRow{label: "environment", value: target.environment, note: target.remoteName})
			fmt.Fprintln(out)
			for _, line := range routeProbeLines(style, probes) {
				fmt.Fprintln(out, line)
			}
			return nil
		},
	}
	command.AddCommand(list, probe)
	return command
}

// routeListLines renders one row per route and per alias: service and
// key, the URL, the certificate state, and the edge verdict where the
// reconciler has one.
func routeListLines(style *clirender.Style, status *client.EnvironmentStatus, ports edgePorts) []string {
	var lines []string
	for _, service := range status.Services {
		// Bucket routes carry their collection so a bucket and an
		// application sharing a key never read alike.
		label := service.Key
		if service.Type == "bucket" {
			label = "buckets." + service.Key
		}
		for _, route := range service.Routes {
			lines = append(lines, routeListLine(style, label+"/"+route.Key, route, ports))
			for _, alias := range route.Aliases {
				lines = append(lines, routeListLine(style, label+"/"+route.Key+" alias", aliasRoute(alias), ports))
			}
		}
	}
	if len(lines) == 0 {
		lines = append(lines, style.Dim("no routes"))
	}
	return lines
}

// routeListLine renders one route row of routeListLines.
func routeListLine(style *clirender.Style, label string, route client.RouteStatus, ports edgePorts) string {
	line := fmt.Sprintf("%-24s  %s", label, style.Link(routeURL(route, ports)))
	switch {
	case route.Deferred():
		line += "  " + style.Yellow("cert deferred · domain not pointing here yet")
	case route.Certificate != nil && route.Certificate.State != "active":
		state := route.Certificate.State
		if limit := rateLimitLabel(route.Certificate); limit != "" {
			state += " · " + limit
		}
		line += "  " + style.Dim("cert ") + state
	case route.Certificate != nil:
		line += "  " + style.Dim("cert active")
	}
	if route.Edge != nil && route.Edge.State != "" {
		line += "  " + style.Dim("edge "+route.Edge.State)
	}
	return line
}

// rateLimitLabel says when a failing certificate's last issuance was
// refused under the CA's rate limits, with the retry time the CA named:
// no redeploy gets a certificate before then. Empty otherwise.
func rateLimitLabel(certificate *client.CertificateStatus) string {
	if certificate.State != "failing" {
		return ""
	}
	limited, until := edge.RateLimited(certificate.Message)
	if !limited {
		return ""
	}
	if until.IsZero() {
		return "rate-limited by the CA"
	}
	return "rate-limited by the CA until " + until.Format("2006-01-02 15:04 MST")
}

// routeProbeLines renders one block per probed route: the verdict, its
// sentence, and one line per address.
func routeProbeLines(style *clirender.Style, probes []client.RouteProbe) []string {
	if len(probes) == 0 {
		return []string{style.Dim("no TLS routes to probe")}
	}
	var lines []string
	for i, probe := range probes {
		if i > 0 {
			lines = append(lines, "")
		}
		verdict := probe.Edge.State
		switch probe.Edge.State {
		case "reachable":
			verdict = style.Green("reachable")
		case "unknown":
			verdict = style.Dim("unknown")
		default:
			verdict = style.Yellow(probe.Edge.State)
		}
		label := probe.Service + "/" + probe.Key
		if probe.Alias {
			label += " alias"
		}
		lines = append(lines, fmt.Sprintf("%s  %s  %s", label, probe.Domain, verdict))
		if probe.Edge.Message != "" {
			lines = append(lines, "  "+style.Dim(probe.Edge.Message))
		}
		for _, address := range probe.Edge.Addresses {
			lines = append(lines, "  "+edgeAddressLine(address))
		}
	}
	return lines
}

// edgeAddressLine mirrors the reconciler's journal wording for one probed
// address.
func edgeAddressLine(address client.EdgeAddress) string {
	var verdict string
	switch address.Outcome {
	case "ours":
		verdict = "answered by this installation"
	case "foreign":
		verdict = "answered by another server"
	default:
		verdict = "did not answer"
	}
	line := address.Address + ": " + verdict
	if detail := strings.TrimSpace(address.Detail); detail != "" {
		line += " (" + detail + ")"
	}
	return line
}
