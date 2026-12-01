package catalog

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/rahutchinson/paper-loop/internal/core"
)

func TestDecide(t *testing.T) {
	ctx := context.Background()
	c, err := Open(filepath.Join(t.TempDir(), "sub", "docs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	now := time.Date(2026, 11, 29, 7, 0, 0, 0, time.UTC)
	c.SetClock(func() time.Time { return now })
	doc := core.Doc{ID: "d1", Name: "Daily 2026-11-28", Folder: "/Daily", Modified: time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)}

	want := func(fetch bool, why string) {
		t.Helper()
		d, err := c.Decide(ctx, "daily", doc, false)
		if err != nil || d.Fetch != fetch || d.Why != why {
			t.Fatalf("Decide = %+v, %v; want %v %q", d, err, fetch, why)
		}
	}
	want(true, "never downloaded")
	c.Done(ctx, "daily", doc, true, "processed")
	want(false, "unchanged since last download")

	doc.Modified = doc.Modified.Add(time.Hour) // ink on the tablet
	want(true, "changed")
	c.Failed(ctx, "daily", doc, true, errors.New("download: timeout"), now.Add(10*time.Minute))
	want(false, "retry at "+now.Add(10*time.Minute).Local().Format("15:04"))
	now = now.Add(11 * time.Minute)
	want(true, "changed")

	// Moved off the tablet folder, then back.
	if err := c.Present(ctx, "/Daily", nil); err != nil {
		t.Fatal(err)
	}
	rows, _ := c.List(ctx)
	if rows[0].Status != Gone || rows[0].Fails != 1 {
		t.Fatalf("after move: %+v", rows[0])
	}
	c.Present(ctx, "/Daily", []core.Doc{doc})
	if rows, _ = c.List(ctx); rows[0].Status != Active {
		t.Fatalf("after return: %+v", rows[0])
	}
	if n, _ := c.Resync(ctx, doc.Name); n != 1 {
		t.Fatal("resync matched nothing")
	}
	want(true, "resync")
}
