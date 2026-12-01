package fakes

import (
	"embed"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// Stroke fixtures: v6 .rm pages written by scripts/make_rm_fixture.py
// (rmscene's own writer, not downloaded data).
//
//go:embed rm/*.rm
var rmFiles embed.FS

// RM returns the bytes of a stroke fixture: "checkbox", "line", "highlight" or
// "empty" (a valid page with no strokes).
func RM(name string) []byte {
	b, err := rmFiles.ReadFile("rm/" + name + ".rm")
	if err != nil {
		panic(fmt.Sprintf("fakes: no rm fixture %q", name))
	}
	return b
}

// NotebookPage is one page of a fake notebook. RM nil means a blank page.
type NotebookPage struct {
	ID string
	RM []byte
}

// WriteNotebook writes an unpacked reMarkable document the way the local
// backend and the renderer expect it:
//
//	<dir>/<name>/<docID>.content   (formatVersion 2, cPages)
//	<dir>/<name>/<docID>.metadata
//	<dir>/<name>/<docID>/<pageID>.rm
//	<dir>/<name>/<docID>.pdf       (when pdf != nil: an annotated PDF)
//
// It returns the document directory.
func WriteNotebook(dir, name, docID string, pages []NotebookPage, pdf []byte) (string, error) {
	doc := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Join(doc, docID), 0o755); err != nil {
		return "", err
	}
	type val struct {
		Value any `json:"value"`
	}
	var cp []map[string]any
	for i, p := range pages {
		e := map[string]any{"id": p.ID, "idx": val{fmt.Sprintf("b%03d", i)}}
		if pdf != nil {
			e["redir"] = val{i}
		}
		cp = append(cp, e)
		if p.RM != nil {
			if err := os.WriteFile(filepath.Join(doc, docID, p.ID+".rm"), p.RM, 0o644); err != nil {
				return "", err
			}
		}
	}
	fileType := "notebook"
	if pdf != nil {
		fileType = "pdf"
		if err := os.WriteFile(filepath.Join(doc, docID+".pdf"), pdf, 0o644); err != nil {
			return "", err
		}
	}
	content, _ := json.MarshalIndent(map[string]any{
		"formatVersion": 2, "fileType": fileType, "orientation": "portrait",
		"cPages": map[string]any{"pages": cp},
	}, "", "  ")
	if err := os.WriteFile(filepath.Join(doc, docID+".content"), content, 0o644); err != nil {
		return "", err
	}
	meta, _ := json.MarshalIndent(map[string]any{"visibleName": name, "type": "DocumentType", "parent": ""}, "", "  ")
	if err := os.WriteFile(filepath.Join(doc, docID+".metadata"), meta, 0o644); err != nil {
		return "", err
	}
	return doc, nil
}

// SetPage writes (or replaces) one page's strokes in a notebook made by
// WriteNotebook, as an edit on the tablet would.
func SetPage(docDir, docID, pageID string, rm []byte) error {
	return os.WriteFile(filepath.Join(docDir, docID, pageID+".rm"), rm, 0o644)
}
