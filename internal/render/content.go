package render

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

type contentPage struct {
	ID string
	// 0-based backing PDF page, or -1 for notebook and inserted blank pages.
	PDFPage int
}

type docContent struct {
	FileType    string // "notebook", "pdf", "epub" (empty on very old files)
	Orientation string // "portrait" or "landscape"
	Pages       []contentPage
}

// rawContent covers both .content layouts: v2 (fw 3.x) cPages.pages[] with
// idx/redir/deleted, and v1 pages[] plus redirectionPageMap[].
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

// Some writers put objects in "pages"; those entries are ignored.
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
		// idx is a fractional index that sorts lexically; without it, trust list order.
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
