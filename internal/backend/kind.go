package backend

import (
	"archive/zip"
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Kinds reported in core.Doc.Kind.
const (
	KindNotebook = "notebook"
	KindPDF      = "pdf"
	KindEPUB     = "epub"
	// KindImage is a photo or scan (.png/.jpg/.jpeg) dropped into a local
	// backend folder. The whole image is one page of "ink", so a photo of
	// handwriting can stand in for a notebook when there is no tablet.
	KindImage = "image"
)

// IsImageExt reports whether ext (lower case, with dot) is an image the
// local backend lists as a KindImage document.
func IsImageExt(ext string) bool { return ext == ".png" || ext == ".jpg" || ext == ".jpeg" }

// DetectKind inspects a Backend.Download result (an .rmdoc/.zip archive, an
// unpacked document directory, or a bare .pdf/.epub) and reports "notebook",
// "pdf" or "epub". It reads the "fileType" of the .content file, falling back
// to whether an embedded .pdf/.epub exists.
func DetectKind(downloaded string) (string, error) {
	switch strings.ToLower(filepath.Ext(downloaded)) {
	case ".pdf":
		return KindPDF, nil
	case ".epub":
		return KindEPUB, nil
	case ".png", ".jpg", ".jpeg":
		return KindImage, nil
	}
	fi, err := os.Stat(downloaded)
	if err != nil {
		return "", err
	}
	var names []string
	var content []byte
	if fi.IsDir() {
		err = filepath.WalkDir(downloaded, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				return nil
			}
			names = append(names, d.Name())
			if content == nil && strings.HasSuffix(d.Name(), ".content") {
				content, err = readLimited(p)
			}
			return err
		})
		if err != nil {
			return "", err
		}
	} else {
		zr, err := zip.OpenReader(downloaded)
		if err != nil {
			return "", err
		}
		defer zr.Close()
		for _, f := range zr.File {
			names = append(names, f.Name)
			if content == nil && strings.HasSuffix(f.Name, ".content") {
				rc, err := f.Open()
				if err != nil {
					return "", err
				}
				content, err = io.ReadAll(io.LimitReader(rc, 8<<20))
				rc.Close()
				if err != nil {
					return "", err
				}
			}
		}
	}
	return kindFrom(content, names), nil
}

func readLimited(p string) ([]byte, error) {
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, 8<<20))
}

func kindFrom(content []byte, names []string) string {
	if content != nil {
		var c struct {
			FileType string `json:"fileType"`
		}
		if json.Unmarshal(content, &c) == nil {
			switch strings.ToLower(c.FileType) {
			case KindPDF:
				return KindPDF
			case KindEPUB:
				return KindEPUB
			case KindNotebook:
				return KindNotebook
			}
		}
	}
	for _, n := range names {
		switch strings.ToLower(filepath.Ext(n)) {
		case ".pdf":
			return KindPDF
		case ".epub":
			return KindEPUB
		}
	}
	return KindNotebook
}
