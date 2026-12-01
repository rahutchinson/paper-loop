package main

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/rahutchinson/paper-loop/internal/catalog"
	"github.com/rahutchinson/paper-loop/internal/config"
)

// catalogPath is the doc catalog, next to the state file.
func catalogPath(cfg config.Config) string {
	return filepath.Join(filepath.Dir(cfg.State.Path), "docs.db")
}

// cmdDocs shows and steers the doc catalog: what the flows track and why
// each doc is (not) downloaded.
//
//	docs                 list every tracked doc
//	docs resync NAME     download NAME on the next pass (and un-ignore it)
//	docs ignore NAME     never download NAME
//	docs unignore NAME   undo ignore
func cmdDocs(ctx context.Context, cfg config.Config, args []string, stdout, stderr io.Writer) int {
	cat, err := catalog.Open(catalogPath(cfg))
	if err != nil {
		fmt.Fprintf(stderr, "paperloop: %v\n", err)
		return 1
	}
	defer cat.Close()
	if len(args) == 0 || args[0] == "list" || args[0] == "--all" {
		all := len(args) > 0 && args[len(args)-1] == "--all"
		return docsList(ctx, cat, all, stdout, stderr)
	}
	if len(args) < 2 {
		fmt.Fprintf(stderr, "usage: paperloop docs [list [--all] | resync NAME | ignore NAME | unignore NAME]\n")
		return 2
	}
	name := strings.Join(args[1:], " ") // doc names have spaces; quoting is optional
	var n int
	switch args[0] {
	case "resync":
		n, err = cat.Resync(ctx, name)
	case "ignore":
		n, err = cat.Ignore(ctx, name)
	case "unignore":
		n, err = cat.Unignore(ctx, name)
	default:
		fmt.Fprintf(stderr, "paperloop docs: unknown subcommand %q\n", args[0])
		return 2
	}
	if err != nil {
		fmt.Fprintf(stderr, "paperloop: %v\n", err)
		return 1
	}
	if n == 0 {
		fmt.Fprintf(stderr, "paperloop docs: no tracked doc named %q (see `paperloop docs --all`)\n", name)
		return 1
	}
	fmt.Fprintf(stdout, "%s: %d row(s) for %q; takes effect on the next pass\n", args[0], n, name)
	return 0
}

func docsList(ctx context.Context, cat *catalog.DB, all bool, stdout, stderr io.Writer) int {
	rows, err := cat.List(ctx)
	if err != nil {
		fmt.Fprintf(stderr, "paperloop: %v\n", err)
		return 1
	}
	tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "FOLDER\tNAME\tFLOW\tSTATUS\tDOWNLOADS\tLAST DOWNLOAD\tNEXT")
	hidden := 0
	for _, r := range rows {
		if r.Status == catalog.Gone && !all {
			hidden++
			continue
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%s\t%s\n", r.Folder, r.Name, r.Scope, r.Status, r.Downloads, when(r.FetchedAt), next(r))
	}
	tw.Flush()
	if hidden > 0 {
		fmt.Fprintf(stdout, "(%d gone doc(s) hidden; --all shows them)\n", hidden)
	}
	return 0
}

func when(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.Local().Format("Jan 2 15:04")
}

// next says what the next pass will do with r.
func next(r catalog.Row) string {
	switch {
	case r.Status == catalog.Ignored:
		return "skip (ignored)"
	case r.Status == catalog.Gone:
		return "skip (moved or deleted)"
	case r.Force:
		return "download (resync)"
	case !r.RetryAt.IsZero():
		return fmt.Sprintf("retry %s (%d fail(s)): %s", when(r.RetryAt), r.Fails, oneLineErr(r.LastError))
	case r.FetchedModified.IsZero():
		return "download (new)"
	case !r.Modified.Equal(r.FetchedModified):
		return "download (changed on tablet)"
	}
	if strings.HasPrefix(r.Result, "gave up") {
		return "skip until it changes (" + oneLineErr(r.Result) + ")"
	}
	return "skip until it changes"
}

func oneLineErr(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 80 {
		s = s[:80] + "..."
	}
	return s
}
