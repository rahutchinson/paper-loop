package render

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Limits on what an archive from the tablet may expand to.
const (
	maxArchiveFiles = 10000
	maxSearchDepth  = 4
)

// isZip reports whether path starts with the zip local-file magic.
func isZip(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	var magic [4]byte
	if _, err := io.ReadFull(f, magic[:]); err != nil {
		return false
	}
	return string(magic[:]) == "PK\x03\x04"
}

// unzip extracts src into dest, refusing entries that escape dest, links,
// and archives that expand past maxBytes or maxArchiveFiles.
func unzip(src, dest string, maxBytes int64) error {
	zr, err := zip.OpenReader(src)
	if err != nil {
		return fmt.Errorf("open archive: %w", err)
	}
	defer zr.Close()
	if len(zr.File) > maxArchiveFiles {
		return fmt.Errorf("archive has %d entries (limit %d)", len(zr.File), maxArchiveFiles)
	}
	var total int64
	for _, f := range zr.File {
		name := filepath.FromSlash(f.Name)
		if !filepath.IsLocal(name) {
			return fmt.Errorf("archive entry %q escapes destination", f.Name)
		}
		target := filepath.Join(dest, name)
		mode := f.Mode()
		switch {
		case mode.IsDir():
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
			continue
		case !mode.IsRegular():
			continue // skip symlinks, devices
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		n, err := extractOne(f, target, maxBytes-total)
		if err != nil {
			return fmt.Errorf("extract %q: %w", f.Name, err)
		}
		total += n
	}
	return nil
}

func extractOne(f *zip.File, target string, budget int64) (int64, error) {
	rc, err := f.Open()
	if err != nil {
		return 0, err
	}
	defer rc.Close()
	out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(out, io.LimitReader(rc, budget+1))
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return n, err
	}
	if n > budget {
		return n, errors.New("archive expands past size limit")
	}
	return n, nil
}

// located is a downloaded document found on disk.
type located struct {
	Dir     string // directory holding <id>.content and <id>/
	ID      string // document id ("" when there is no .content)
	Content *docContent
	PDF     string   // backing PDF, if any
	LooseRM []string // .rm files when there is no .content, sorted by name
}

// locate finds the document inside root (an unpacked archive or a download
// directory). preferID, when it names one of several .content files, wins.
func locate(root, preferID string) (located, error) {
	var contents, pdfs, rms []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		if d.IsDir() {
			if rel != "." && strings.Count(rel, string(filepath.Separator))+1 > maxSearchDepth {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		switch strings.ToLower(filepath.Ext(p)) {
		case ".content":
			contents = append(contents, p)
		case ".pdf":
			pdfs = append(pdfs, p)
		case ".rm":
			rms = append(rms, p)
		}
		return nil
	})
	if err != nil {
		return located{}, err
	}
	sort.Strings(contents)
	sort.Strings(pdfs)
	sort.Strings(rms)

	if len(contents) > 0 {
		pick := contents[0]
		if preferID != "" {
			for _, c := range contents {
				if strings.TrimSuffix(filepath.Base(c), filepath.Ext(c)) == filepath.Base(preferID) {
					pick = c
				}
			}
		}
		b, err := os.ReadFile(pick)
		if err != nil {
			return located{}, err
		}
		dc, err := parseContent(b)
		if err != nil {
			return located{}, err
		}
		loc := located{
			Dir:     filepath.Dir(pick),
			ID:      strings.TrimSuffix(filepath.Base(pick), filepath.Ext(pick)),
			Content: &dc,
		}
		if p := filepath.Join(loc.Dir, loc.ID+".pdf"); fileExists(p) {
			loc.PDF = p
		} else if len(pdfs) == 1 && dc.FileType != "notebook" {
			loc.PDF = pdfs[0]
		}
		return loc, nil
	}
	if len(rms) > 0 {
		loc := located{Dir: root, LooseRM: rms}
		if len(pdfs) == 1 {
			loc.PDF = pdfs[0]
		}
		return loc, nil
	}
	if len(pdfs) >= 1 {
		return located{Dir: root, PDF: pdfs[0]}, nil
	}
	return located{}, errors.New("no .content, .rm or .pdf found in download")
}

func fileExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.Mode().IsRegular()
}
