package lawpaydocuseal

import (
	"bytes"
	"context"
	"errors"
	"image/png"
	"io"
	"sync"

	"github.com/klippa-app/go-pdfium"
	"github.com/klippa-app/go-pdfium/requests"
	"github.com/klippa-app/go-pdfium/webassembly"
	"github.com/tetratelabs/wazero"
)

// Page pictures for the field placement screen (PRD 11.4). The core keeps a PDF of the
// file (the file itself, or a DOCX's PDF preview rendition) but no page pictures, so the
// module draws them with PDFium compiled to WebAssembly and run inside the module's own
// process. The WebAssembly sandbox gets no file system and no network: it reads only the
// bytes handed to it.

// pageSize is one page's size in PDF points, pages counted from 1.
type pageSize struct {
	Page   int     `json:"page"`
	Width  float64 `json:"width_pt"`
	Height float64 `json:"height_pt"`
}

// errUnreadablePDF is a PDF the renderer can't open or that has no pages.
var errUnreadablePDF = errors.New("the PDF can't be read")

// pdfRenderer is one PDFium instance shared by the process; PDFium runs one call at a
// time, so mu serializes them.
type pdfRenderer struct {
	once sync.Once
	mu   sync.Mutex
	inst pdfium.Pdfium
	err  error
}

var renderer pdfRenderer

func (r *pdfRenderer) instance(ctx context.Context) (pdfium.Pdfium, error) {
	r.once.Do(func() {
		pool, err := webassembly.Init(webassembly.Config{MinIdle: one, MaxIdle: one, MaxTotal: one,
			FSConfig: wazero.NewFSConfig(), Stdout: io.Discard, Stderr: io.Discard})
		if err != nil {
			r.err = err
			return
		}
		r.inst, r.err = pool.GetInstanceWithContext(context.WithoutCancel(ctx))
	})
	return r.inst, r.err
}

// withDocument opens pdf, runs f on it and closes it.
func (r *pdfRenderer) withDocument(ctx context.Context, pdf []byte, f func(inst pdfium.Pdfium, doc *requests.Page) error) error {
	inst, err := r.instance(ctx)
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	b := pdf
	doc, err := inst.OpenDocument(&requests.OpenDocument{File: &b})
	if err != nil {
		return errUnreadablePDF
	}
	defer func() { _, _ = inst.FPDF_CloseDocument(&requests.FPDF_CloseDocument{Document: doc.Document}) }()
	return f(inst, &requests.Page{ByIndex: &requests.PageByIndex{Document: doc.Document}})
}

// pageSizes reads the size of every page.
func pageSizes(ctx context.Context, pdf []byte) ([]pageSize, error) {
	var out []pageSize
	err := renderer.withDocument(ctx, pdf, func(inst pdfium.Pdfium, p *requests.Page) error {
		n, err := inst.FPDF_GetPageCount(&requests.FPDF_GetPageCount{Document: p.ByIndex.Document})
		if err != nil || n.PageCount < one {
			return errUnreadablePDF
		}
		for i := zero; i < n.PageCount; i++ {
			sz, err := inst.FPDF_GetPageSizeByIndex(&requests.FPDF_GetPageSizeByIndex{Document: p.ByIndex.Document, Index: i})
			if err != nil || sz.Width <= zero || sz.Height <= zero {
				return errUnreadablePDF
			}
			out = append(out, pageSize{Page: i + one, Width: sz.Width, Height: sz.Height})
		}
		return nil
	})
	return out, err
}

// pagePNG draws one page (counted from 1) as a PNG.
func pagePNG(ctx context.Context, pdf []byte, page int) ([]byte, error) {
	var buf bytes.Buffer
	err := renderer.withDocument(ctx, pdf, func(inst pdfium.Pdfium, p *requests.Page) error {
		p.ByIndex.Index = page - one
		res, err := inst.RenderPageInDPI(&requests.RenderPageInDPI{Page: *p, DPI: pageImageDPI})
		if err != nil {
			return errUnreadablePDF
		}
		defer res.Cleanup()
		return png.Encode(&buf, res.Result.Image)
	})
	return buf.Bytes(), err
}

// ---- the placement screen's page cache ----

// placedPDF is a PDF one user opened on the placement screen, held so its pages draw
// without fetching the file again for every picture.
type placedPDF struct {
	key, user, file string
	pdf             []byte
	pages           []pageSize
	png             map[int][]byte
}

// pageCache holds the last few PDFs opened on the placement screen. It is bounded by
// count, not by time; the oldest goes first.
type pageCache struct {
	mu    sync.Mutex
	order []string
	items map[string]*placedPDF
}

func (c *pageCache) put(p *placedPDF) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.items == nil {
		c.items = map[string]*placedPDF{}
	}
	c.items[p.key] = p
	c.order = append(c.order, p.key)
	for len(c.order) > pageCacheEntries {
		delete(c.items, c.order[zero])
		c.order = c.order[one:]
	}
}

func (c *pageCache) get(key, user string) (*placedPDF, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	p, ok := c.items[key]
	if !ok || p.user != user {
		return nil, false
	}
	return p, true
}

// image is page's PNG, drawn once.
func (c *pageCache) image(ctx context.Context, p *placedPDF, page int) ([]byte, error) {
	c.mu.Lock()
	b, ok := p.png[page]
	c.mu.Unlock()
	if ok {
		return b, nil
	}
	b, err := pagePNG(ctx, p.pdf, page)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	p.png[page] = b
	c.mu.Unlock()
	return b, nil
}
