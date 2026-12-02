package backend

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/rahutchinson/paper-loop/internal/core"
)

// Local mirrors tablet folders as a directory tree. A document is a .pdf/.epub,
// an .rmdoc/.zip archive, an unpacked notebook dir, or a .png/.jpg photo of a page.
// Doc.ID is the path under root; Doc.Modified is the newest mtime inside it.
type Local struct {
	root string
}

var _ core.Backend = (*Local)(nil)

func NewLocal(root string) (*Local, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return nil, err
	}
	return &Local{root: abs}, nil
}

func (l *Local) Name() string { return "local" }

func (l *Local) Root() string { return l.root }

// Cleaning the path as rooted keeps ".." from escaping root.
func (l *Local) dir(folder string) string {
	return filepath.Join(l.root, filepath.FromSlash(cleanFolder(folder)))
}

func isArchiveExt(ext string) bool { return ext == ".rmdoc" || ext == ".zip" }

func isDocExt(ext string) bool {
	return ext == ".pdf" || ext == ".epub" || isArchiveExt(ext)
}

func (l *Local) List(ctx context.Context, folder string) ([]core.Doc, error) {
	folder = cleanFolder(folder)
	dir := l.dir(folder)
	ents, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var docs []core.Doc
	for _, e := range ents {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		name := e.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		full := filepath.Join(dir, name)
		rel, _ := filepath.Rel(l.root, full)
		doc := core.Doc{ID: filepath.ToSlash(rel), Folder: folder}
		info, err := os.Stat(full) // follow symlinks
		if err != nil {
			continue
		}
		if info.IsDir() {
			isNB, mod, err := notebookDir(full)
			if err != nil {
				return nil, err
			}
			if !isNB {
				continue
			}
			doc.Name, doc.Kind, doc.Modified = name, KindNotebook, mod
			if k, err := DetectKind(full); err == nil {
				doc.Kind = k
			}
		} else {
			ext := strings.ToLower(filepath.Ext(name))
			if !isDocExt(ext) && !IsImageExt(ext) {
				continue
			}
			doc.Name = strings.TrimSuffix(name, filepath.Ext(name))
			doc.Modified = info.ModTime()
			switch ext {
			case ".pdf":
				doc.Kind = KindPDF
			case ".epub":
				doc.Kind = KindEPUB
			case ".png", ".jpg", ".jpeg":
				doc.Kind = KindImage
			default:
				doc.Kind = KindNotebook
				if k, err := DetectKind(full); err == nil {
					doc.Kind = k
				}
			}
		}
		// Copy/sync tools may keep only minute mtimes; key such docs by content.
		doc.Coarse = doc.Modified.Second() == 0 && doc.Modified.Nanosecond() == 0
		docs = append(docs, doc)
	}
	return docs, nil
}

func notebookDir(dir string) (bool, time.Time, error) {
	var isNB bool
	var newest time.Time
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.ModTime().After(newest) {
			newest = info.ModTime()
		}
		// Look no deeper, so a folder holding notebooks is not mistaken for one.
		depth := strings.Count(filepath.ToSlash(strings.TrimPrefix(p, dir)), "/")
		if d.IsDir() && depth >= 2 {
			return filepath.SkipDir
		}
		if !d.IsDir() {
			switch strings.ToLower(filepath.Ext(d.Name())) {
			case ".content":
				isNB = isNB || depth == 1
			case ".rm":
				isNB = isNB || depth <= 2
			}
		}
		return nil
	})
	return isNB, newest, err
}

func (l *Local) resolve(id string) (string, error) {
	clean := path.Clean("/" + filepath.ToSlash(id))
	if clean == "/" {
		return "", fmt.Errorf("local: bad doc id %q", id)
	}
	return filepath.Join(l.root, filepath.FromSlash(clean)), nil
}

func (l *Local) Download(ctx context.Context, doc core.Doc, destDir string) (string, error) {
	src, err := l.resolve(doc.ID)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(src)
	if err != nil {
		return "", fmt.Errorf("local download %s: %w", doc.ID, err)
	}
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return "", err
	}
	out, err := os.MkdirTemp(destDir, "local-")
	if err != nil {
		return "", err
	}
	dst := filepath.Join(out, filepath.Base(src))
	if info.IsDir() {
		err = copyTree(ctx, src, dst)
	} else {
		err = copyFile(src, dst)
	}
	if err != nil {
		os.RemoveAll(out)
		return "", err
	}
	return dst, nil
}

// Upload replaces any doc with the same visible name, in any form. It writes to a
// temp name and renames, so a concurrent List never sees a partial file.
func (l *Local) Upload(ctx context.Context, localPath, folder string) error {
	base := filepath.Base(localPath)
	ext := strings.ToLower(filepath.Ext(base))
	if ext != ".pdf" && ext != ".epub" && ext != ".rmdoc" {
		return fmt.Errorf("local upload %s: only .pdf, .epub and .rmdoc are supported", localPath)
	}
	name := strings.TrimSuffix(base, filepath.Ext(base))
	dir := l.dir(folder)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".upload-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := copyInto(tmp, localPath); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	// Remove other representations of the same visible name.
	ents, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range ents {
		n := e.Name()
		if strings.HasPrefix(n, ".") || n == base {
			continue
		}
		full := filepath.Join(dir, n)
		if e.IsDir() {
			if n == name {
				if isNB, _, _ := notebookDir(full); isNB {
					if err := os.RemoveAll(full); err != nil {
						return err
					}
				}
			}
			continue
		}
		if isDocExt(strings.ToLower(filepath.Ext(n))) && strings.TrimSuffix(n, filepath.Ext(n)) == name {
			if err := os.Remove(full); err != nil {
				return err
			}
		}
	}
	return os.Rename(tmpName, filepath.Join(dir, base))
}

func copyFile(src, dst string) error {
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if err := copyInto(out, src); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func copyInto(w io.Writer, src string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	_, err = io.Copy(w, in)
	return err
}

func copyTree(ctx context.Context, src, dst string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if !d.Type().IsRegular() {
			return nil // skip symlinks and specials
		}
		return copyFile(p, target)
	})
}

func (l *Local) Move(ctx context.Context, doc core.Doc, folder string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	src := filepath.Join(l.root, filepath.FromSlash(doc.ID))
	if rel, err := filepath.Rel(l.root, src); err != nil || strings.HasPrefix(rel, "..") {
		return fmt.Errorf("local: move %q: outside the root", doc.ID)
	}
	dst := l.dir(cleanFolder(folder))
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	return os.Rename(src, filepath.Join(dst, filepath.Base(src)))
}
