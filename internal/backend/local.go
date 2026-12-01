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

// Local is a core.Backend over a plain directory tree that mirrors tablet
// folders: <root>/Sketches, ... Each folder holds documents as
//
//   - <name>.pdf / <name>.epub          (Kind pdf / epub)
//   - <name>.rmdoc / <name>.zip         (rmapi-style archive; Kind from .content)
//   - <name>/ containing a .content or .rm files (an unpacked notebook)
//   - <name>.png / .jpg / .jpeg         (Kind image: a photo or scan of a
//     handwritten page, read as one inked page; for testing without a tablet)
//
// Any other sub-directory is a sub-folder and is not listed. Names starting
// with "." are ignored. Doc.ID is the slash-separated path relative to root
// and Doc.Modified the newest mtime in the document (for a directory, of any
// file inside it), so annotating a page bumps it.
type Local struct {
	root string
}

var _ core.Backend = (*Local)(nil)

// NewLocal returns a local backend rooted at root (created if missing).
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

// Name implements core.Backend.
func (l *Local) Name() string { return "local" }

// Root is the directory the backend serves.
func (l *Local) Root() string { return l.root }

// dir maps a tablet folder to a directory under root; cleaning the path as
// rooted first keeps ".." from escaping root.
func (l *Local) dir(folder string) string {
	return filepath.Join(l.root, filepath.FromSlash(cleanFolder(folder)))
}

func isArchiveExt(ext string) bool { return ext == ".rmdoc" || ext == ".zip" }

func isDocExt(ext string) bool {
	return ext == ".pdf" || ext == ".epub" || isArchiveExt(ext)
}

// List implements core.Backend. A missing folder yields no docs.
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
		// A directory tree may come from a copy or sync tool that keeps only
		// minute (or coarser) mtimes; key such docs by content instead.
		doc.Coarse = doc.Modified.Second() == 0 && doc.Modified.Nanosecond() == 0
		docs = append(docs, doc)
	}
	return docs, nil
}

// notebookDir reports whether dir is an unpacked document (has a .content or
// .rm file anywhere inside) and the newest mtime of anything in it.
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
		// A notebook is <name>/<id>.content plus <name>/<id>/<page>.rm. Look
		// no deeper, so a plain folder holding notebooks (Finished/<model>/)
		// is not itself mistaken for one.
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

// resolve maps a Doc.ID back to a path, refusing anything outside root.
func (l *Local) resolve(id string) (string, error) {
	clean := path.Clean("/" + filepath.ToSlash(id))
	if clean == "/" {
		return "", fmt.Errorf("local: bad doc id %q", id)
	}
	return filepath.Join(l.root, filepath.FromSlash(clean)), nil
}

// Download implements core.Backend: the document (file or directory) is
// copied into a fresh directory under destDir and that copy's path returned.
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

// Upload implements core.Backend: localPath is copied into folder (created if
// missing) under its own base name. Any existing document with the same
// visible name, in whatever form, is replaced. The new file is written to a
// temp name and renamed so a concurrent List never sees a partial file.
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

// Move moves doc (a file or notebook directory, identified by its ID, the
// path relative to the root) into folder, creating folder if missing.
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
