package main

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/Hinkolas/skali/internal/client"
	"github.com/Hinkolas/skali/internal/clirender"
	"github.com/Hinkolas/skali/internal/gitsource"
	"github.com/Hinkolas/skali/internal/utils"
)

// deployLineage is a direct deploy's view of its checkout against the
// commit the environment runs: what it reports to the server and what it
// tells the deployer.
type deployLineage struct {
	// supported: the server serves the environment's source, so the open
	// may carry the source and lineage fields.
	supported bool
	// mode is the environment's lineage mode (gitsource modes).
	mode string
	// head is the checkout's source, nil outside git.
	head *gitsource.Source
	// live is the commit the environment runs, nil when none was recorded.
	live  *client.LiveSource
	check gitsource.Check
}

// inspectLineage reads the checkout's source and the environment's running
// commit, compares them (fetching the remotes once when the running commit
// is not in the checkout), and prints the source and running rows of the
// header. A server that predates lineage yields an unsupported result that
// sends nothing.
func inspectLineage(ctx context.Context, out io.Writer, api *client.Client, environmentID, root string) (*deployLineage, error) {
	style := clirender.StyleFor(out)
	lineage := &deployLineage{}
	head, err := gitsource.Inspect(ctx, root)
	if err != nil {
		fmt.Fprintf(out, "  %s\n", style.Yellow("warning: could not read the git checkout: "+err.Error()))
		head = nil
	}
	lineage.head = head
	envSource, supported, err := api.GetEnvironmentSource(ctx, environmentID)
	if err != nil {
		return nil, err
	}
	printSourceRow(out, style, head)
	if !supported {
		return lineage, nil
	}
	lineage.supported = true
	lineage.mode = envSource.Lineage
	lineage.live = envSource.Live
	if lineage.mode == gitsource.ModeOff {
		return lineage, nil
	}
	var live *gitsource.Source
	if lineage.live != nil {
		live = &lineage.live.Source
	}
	lineage.check, err = gitsource.Relate(ctx, root, head, live, gitsource.RelateOptions{
		Fetch: true,
		OnFetch: func() {
			fmt.Fprintf(out, "  %s\n", style.Dim("fetching remotes to look for "+live.Short()+"..."))
		},
	})
	if err != nil {
		fmt.Fprintf(out, "  %s\n", style.Yellow("warning: could not compare the checkout with the running commit: "+err.Error()))
		// The server counts a missing verdict as unverified.
		lineage.check = gitsource.Check{Relation: gitsource.RelationUnverified}
	}
	if lineage.live != nil {
		printHeader(out, style, headerRow{"running", describeLive(lineage.live), describeRelation(lineage.check)})
	}
	if lineage.check.FetchErr != nil {
		fmt.Fprintf(out, "  %s\n", style.Yellow("warning: fetching the remotes failed: "+lineage.check.FetchErr.Error()))
	}
	return lineage, nil
}

// printSourceRow prints the checkout's commit, or that there is none to
// record.
func printSourceRow(out io.Writer, style *clirender.Style, head *gitsource.Source) {
	if head == nil {
		printHeader(out, style, headerRow{"source", style.Dim("no git commit"), "nothing to record or compare"})
		return
	}
	value := head.Short()
	if head.Branch != "" {
		value += " " + head.Branch
	}
	var notes []string
	if head.Dirty {
		notes = append(notes, "uncommitted changes")
	}
	if head.Unpushed {
		notes = append(notes, "not pushed")
	}
	if len(notes) > 0 {
		value += " " + style.Yellow(strings.Join(notes, ", "))
	}
	printHeader(out, style, headerRow{"source", value, head.Subject})
}

// describeLive names the running commit, its deployer, and when.
func describeLive(live *client.LiveSource) string {
	text := live.Short()
	if live.ActorName != "" {
		text += " by " + live.ActorName
	}
	text += ", " + utils.HumanSince(live.DeployedAt)
	if live.Dirty {
		text += ", with uncommitted changes"
	}
	return text
}

// describeRelation is the header note on the running row.
func describeRelation(check gitsource.Check) string {
	switch check.Relation {
	case gitsource.RelationSame:
		return "your checkout is at this commit"
	case gitsource.RelationAhead:
		return fmt.Sprintf("your checkout builds on it, %s ahead", utils.PluralCount(check.Ahead, "commit"))
	case gitsource.RelationContains:
		return "your checkout contains its changes"
	case gitsource.RelationBehind:
		return fmt.Sprintf("your checkout is %s behind", utils.PluralCount(check.MissingCount, "commit"))
	case gitsource.RelationDiverged:
		return fmt.Sprintf("your checkout lacks %s of it", utils.PluralCount(check.MissingCount, "commit"))
	case gitsource.RelationUnknown:
		return "not in your checkout or on its remotes"
	case gitsource.RelationUnverified:
		return "cannot be compared with this checkout"
	}
	return ""
}

// request fills the source and lineage fields of the open; nothing
// against a server that predates them.
func (l *deployLineage) request(request *client.DeployRequest) {
	if l == nil || !l.supported {
		return
	}
	request.Source = l.head
	if l.mode == gitsource.ModeOff {
		return
	}
	request.Lineage = &gitsource.Lineage{Relation: l.check.Relation}
	if l.live != nil {
		request.Lineage.Base = l.live.Commit
	}
}

// enforce applies the environment's lineage mode before the deploy opens,
// the way the server will: under enforce a checkout that does not contain
// the running commit is refused unless --bypass-protection is passed by an
// environment admin, under warn it is only reported. A plan only reports
// what the deploy would meet. It also reminds the deployer to push a
// commit others will need.
func (l *deployLineage) enforce(out io.Writer, environment, access string, opts *deployOptions, planOnly bool) error {
	if l == nil || !l.supported || l.mode == gitsource.ModeOff {
		return nil
	}
	style := clirender.StyleFor(out)
	if l.head != nil && l.head.Unpushed && l.mode == gitsource.ModeEnforce {
		fmt.Fprintf(out, "%s\n", style.Yellow(fmt.Sprintf(
			"note: %s is not pushed; push it after this deploy, or the next deploy to %s from another checkout is refused",
			l.head.Short(), environment)))
	}
	if l.live == nil || l.check.Relation.Contained() {
		return nil
	}
	message := l.divergedMessage(environment)
	switch {
	case l.mode == gitsource.ModeWarn:
		fmt.Fprintf(out, "%s\n", style.Yellow("warning: "+message+"\n"+
			"  "+environment+" only warns about this (lineage: warn)"))
		return nil
	case planOnly:
		fmt.Fprintf(out, "%s\n", style.Yellow("warning: "+message+"\n"+l.remedy()))
		return nil
	case opts.BypassProtection:
		if !roleAtLeast(access, "admin") {
			return fmt.Errorf("bypassing protection needs admin on environment %s (your role: %s)", environment, access)
		}
		fmt.Fprintf(out, "%s   %s\n", style.Dim("protection"), style.Yellow(
			"bypassed: deploying over "+l.live.Short()+" without its changes (recorded on the run)"))
		return nil
	}
	return fmt.Errorf("%s\n%s", message, l.remedy())
}

// divergedMessage says which commit the environment runs and why the
// checkout does not keep it, listing the commits it would drop.
func (l *deployLineage) divergedMessage(environment string) string {
	live := l.live
	running := live.Short()
	if live.Subject != "" {
		running += " (" + live.Subject + ")"
	}
	if live.ActorName != "" {
		running += ", deployed by " + live.ActorName
	}
	when := utils.HumanSince(live.DeployedAt)
	if !strings.HasSuffix(when, " ago") {
		when = "on " + when
	}
	running += " " + when
	check := l.check
	var why string
	switch check.Relation {
	case gitsource.RelationBehind:
		why = fmt.Sprintf("your checkout is %s behind it", utils.PluralCount(check.MissingCount, "commit"))
	case gitsource.RelationDiverged:
		why = fmt.Sprintf("your checkout has diverged from it and lacks %s", utils.PluralCount(check.MissingCount, "commit"))
	case gitsource.RelationUnknown:
		why = "that commit is neither in your checkout nor on its remotes, so it was probably never pushed"
	default:
		why = "this checkout has no git commit to compare with it"
	}
	lines := []string{fmt.Sprintf("environment %s runs %s; %s. Deploying would drop its changes.", environment, running, why)}
	for _, commit := range check.Missing {
		lines = append(lines, "    "+commit)
	}
	if check.MissingCount > len(check.Missing) {
		lines = append(lines, fmt.Sprintf("    ... and %d more", check.MissingCount-len(check.Missing)))
	}
	return strings.Join(lines, "\n")
}

// remedy names the way forward for the relation.
func (l *deployLineage) remedy() string {
	var fix string
	switch l.check.Relation {
	case gitsource.RelationBehind, gitsource.RelationDiverged:
		fix = "pull or merge those commits, then deploy again"
	case gitsource.RelationUnknown:
		who := "whoever deployed it"
		if l.live.ActorName != "" {
			who = l.live.ActorName
		}
		fix = "ask " + who + " to push " + l.live.Short() + ", then pull and deploy again"
	default:
		fix = "deploy from a git checkout that contains " + l.live.Short()
	}
	return "  " + fix + "\n" +
		"  environment admins may pass --bypass-protection to deploy anyway (recorded on the run)"
}
