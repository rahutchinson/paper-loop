package fakes

import (
	"embed"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// v6 .rm pages written by scripts/make_rm_fixture.py.
//
//go:embed rm/*.rm
var rmFiles embed.FS

// RM: "checkbox", "line", "highlight" or "empty".
func RM(name string) []byte {
	b, err := rmFiles.ReadFile("rm/" + name + ".rm")
	if err != nil {
		panic(fmt.Sprintf("fakes: no rm fixture %q", name))
	}
	return b
}

// NotebookPage: RM nil means a blank page.
type NotebookPage struct {
	ID string
	RM []byte
}

// WriteNotebook writes an unpacked document (.content, .metadata, <docID>/<page>.rm, optional .pdf).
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

func SetPage(docDir, docID, pageID string, rm []byte) error {
	return os.WriteFile(filepath.Join(docDir, docID, pageID+".rm"), rm, 0o644)
}
