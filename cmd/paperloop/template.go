package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/rahutchinson/paper-loop/internal/config"
	"github.com/rahutchinson/paper-loop/internal/core"
	"github.com/rahutchinson/paper-loop/internal/flows"
	"github.com/rahutchinson/paper-loop/internal/pdf"
)

// A subfolder of /Sketches is never read as a sketch.
const templateFolder = core.FolderSketches + "/Templates"

func cmdTemplate(ctx context.Context, cfg config.Config, g globals, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("template", flag.ContinueOnError)
	fs.SetOutput(stderr)
	push := fs.Bool("push", false, "upload it to "+templateFolder)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "paperloop template: unexpected arguments %v\n", fs.Args())
		return 2
	}
	path, err := writeTemplate(cfg)
	if err != nil {
		fmt.Fprintf(stderr, "paperloop: %v\n", err)
		return 1
	}
	fmt.Fprintln(stdout, path)
	if !*push {
		return 0
	}
	be, err := newBackend(cfg)
	if err != nil {
		fmt.Fprintf(stderr, "paperloop: %v\n", err)
		return 1
	}
	if g.dryRun {
		be = &flows.DryBackend{Real: be, Dir: filepath.Join(cfg.Work.Dir, "dry-run"), Out: stdout}
	}
	if err := be.Upload(ctx, path, templateFolder); err != nil {
		fmt.Fprintf(stderr, "paperloop: upload: %v\n", err)
		return 1
	}
	if !g.dryRun {
		fmt.Fprintf(stdout, "uploaded %q to %s\n", pdf.TemplateName, templateFolder)
	}
	return 0
}

func writeTemplate(cfg config.Config) (string, error) {
	size, err := pdf.SizeByName(cfg.PDF.Device)
	if err != nil {
		return "", err
	}
	doc, err := pdf.SketchTemplate(pdf.Options{Size: size})
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(cfg.Work.Dir, 0o755); err != nil {
		return "", err
	}
	path := filepath.Join(cfg.Work.Dir, pdf.TemplateName+".pdf")
	return path, doc.WriteFile(path)
}
