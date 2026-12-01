package render

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// contentPage is one page of a document as listed in its .content file.
type contentPage struct {
	ID string
	// PDFPage is the 0-based page of the backing PDF this page shows, or -1
	// for notebook pages and blank pages inserted into a PDF.
	PDFPage int
}

// docContent is the subset of a reMarkable .content file the renderer needs.
type docContent struct {
	FileType    string // "notebook", "pdf", "epub" (empty on very old files)
	Orientation string // "portrait" or "landscape"
	Pages       []contentPage
}

// rawContent covers both layouts of the .content JSON:
//   - formatVersion 2 (firmware 3.x): cPages.pages[] with id, idx (CRDT sort
//     key), redir (backing PDF page) and an optional deleted marker.
//   - formatVersion 1 / older: pages[] of ids plus redirectionPageMap[].
type rawContent struct {
	FileType           string `json:"fileType"`
	Orientation        string `json:"orientation"`
	Pages              []string
	RedirectionPageMap []int `json:"redirectionPageMap"`
	CPages             *struct {
		Pages []struct {
			ID  string `json:"id"`
			Idx *struct {
				Value string `json:"value"`
			} `json:"idx"`
			Redir *struct {
				Value *int `json:"value"`
			} `json:"redir"`
			Deleted *struct {
				Value int `json:"value"`
			} `json:"deleted"`
		} `json:"pages"`
	} `json:"cPages"`
}

// UnmarshalJSON tolerates a "pages" field that is not a list of strings
// (some writers emit objects there); such entries are ignored.
func (r *rawContent) UnmarshalJSON(b []byte) error {
	type alias rawContent
	var a struct {
		alias
		Pages json.RawMessage `json:"pages"`
	}
	if err := json.Unmarshal(b, &a); err != nil {
		return err
	}
	*r = rawContent(a.alias)
	if len(a.Pages) > 0 {
		var ids []string
		if json.Unmarshal(a.Pages, &ids) == nil {
			r.Pages = ids
		}
	}
	return nil
}

func parseContent(b []byte) (docContent, error) {
	var raw rawContent
	if err := json.Unmarshal(b, &raw); err != nil {
		return docContent{}, fmt.Errorf("parse .content: %w", err)
	}
	dc := docContent{
		FileType:    strings.ToLower(raw.FileType),
		Orientation: strings.ToLower(raw.Orientation),
	}
	if raw.CPages != nil && len(raw.CPages.Pages) > 0 {
		type keyed struct {
			key string
			p   contentPage
		}
		var ks []keyed
		for _, p := range raw.CPages.Pages {
			if p.ID == "" || (p.Deleted != nil && p.Deleted.Value != 0) {
				continue
			}
			cp := contentPage{ID: p.ID, PDFPage: -1}
			if p.Redir != nil && p.Redir.Value != nil && *p.Redir.Value >= 0 {
				cp.PDFPage = *p.Redir.Value
			}
			k := keyed{p: cp}
			if p.Idx != nil {
				k.key = p.Idx.Value
			}
			ks = append(ks, k)
		}
		// idx values are fractional-index strings that sort lexically into
		// page order. If any entry lacks one, trust the list order instead.
		allKeyed := true
		for _, k := range ks {
			if k.key == "" {
				allKeyed = false
				break
			}
		}
		if allKeyed {
			sort.SliceStable(ks, func(a, b int) bool { return ks[a].key < ks[b].key })
		}
		for _, k := range ks {
			dc.Pages = append(dc.Pages, k.p)
		}
		return dc, nil
	}
	for i, id := range raw.Pages {
		cp := contentPage{ID: id, PDFPage: -1}
		if dc.FileType == "pdf" || dc.FileType == "epub" {
			cp.PDFPage = i
			if i < len(raw.RedirectionPageMap) {
				cp.PDFPage = raw.RedirectionPageMap[i]
			}
			if cp.PDFPage < 0 {
				cp.PDFPage = -1
			}
		}
		dc.Pages = append(dc.Pages, cp)
	}
	return dc, nil
}
