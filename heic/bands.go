package heic

import (
	"image"
	"slices"
	"sync"

	"github.com/gen2brain/h265/hevc"
)

// bandLead is the rows a band keeps of the one above it, which are those a
// strip beginning on the last of them takes in.
const bandLead = 4

// bands puts a grid on a canvas a row of tiles at a time, so that the whole of
// it is never held both as planes and as pixels.
type bands struct {
	g      gridInfo
	begin  func(first *hevc.Picture, g gridInfo) (*hevc.Picture, error)
	canvas *canvas
	// grid is the stitched picture without planes, cropped as its item asks.
	grid  *hevc.Picture
	tileH int
	// lead is the last rows of the band drawn before, which are the first of
	// the next.
	lead *hevc.Picture

	mu   sync.Mutex
	open map[int]*band
	free []*hevc.Picture
	next int
}

// band is a row of tiles with the bandLead rows above it, short of missing
// tiles.
type band struct {
	pic     *hevc.Picture
	missing int
}

// banded reports whether decodeBands takes an item: an opaque grid that is
// returned as RGB.
func (f *file) banded(it *item, o Options) bool {
	return it.typ == "grid" && !it.unsupported && !o.ToYCbCr && f.alphaOf(it.id) == nil &&
		slices.ContainsFunc(f.meta.refsTo("dimg", it.id), func(id uint32) bool {
			return f.alphaOf(id) == nil
		})
}

// decodeBands is decodeItemImage for an item that is banded.
func (f *file) decodeBands(it *item, o Options) (image.Image, ColorInfo, error) {
	var ci ColorInfo

	b := &bands{open: map[int]*band{}}

	b.begin = func(first *hevc.Picture, g gridInfo) (*hevc.Picture, error) {
		b.g, b.tileH = g, first.CropH
		b.grid = &hevc.Picture{
			CropW: g.w, CropH: g.h, ChromaFormat: first.ChromaFormat, BitDepth: first.BitDepth,
		}

		b.lead = newGrid(first, gridInfo{w: g.w, h: bandLead})

		clapped := f.clip(it, b.grid)
		ci = f.colorInfo(it, first)

		var err error

		b.canvas, err = f.newCanvas(it, b.grid, nil, ci, o, clapped)

		return b.grid, err
	}

	if _, err := f.decodeGrid(it, b); err != nil {
		return nil, ci, err
	}

	return b.canvas.image(), ci, nil
}

// place copies tile i into its band, and draws the bands that completes.
func (b *bands) place(p *hevc.Picture, i int) {
	row := i / b.g.cols

	b.mu.Lock()
	at := b.at(row, p)
	b.mu.Unlock()

	blit(at.pic, p, b.g, i, p.CropW, p.CropH, row*b.tileH-bandLead)

	b.mu.Lock()
	defer b.mu.Unlock()

	at.missing--

	for at = b.open[b.next]; at != nil && at.missing == 0; at = b.open[b.next] {
		b.draw(at.pic)
		b.free = append(b.free, at.pic)
		delete(b.open, b.next)
		b.next++
	}
}

// at is the band of a row of tiles like p, with b.mu held.
func (b *bands) at(row int, p *hevc.Picture) *band {
	at := b.open[row]
	if at != nil {
		return at
	}

	at = &band{missing: b.g.cols}

	if n := len(b.free); n != 0 {
		at.pic, b.free = b.free[n-1], b.free[:n-1]
	} else {
		// The tiles of a single row may be much taller than the picture.
		at.pic = newGrid(p, gridInfo{w: b.g.w, h: bandLead + min(b.tileH, b.g.h)})
	}

	b.open[row] = at

	return at
}

// draw converts the rows the next band completes. Its last one waits for the
// chroma below it, unless there is none.
func (b *bands) draw(pic *hevc.Picture) {
	top := b.next * b.tileH
	from, to := top-1, top+b.tileH-1

	if b.next == b.g.rows-1 {
		to = b.g.h
	}

	// The width is rounded up for the chroma of an odd one.
	blit(pic, b.lead, b.g, 0, pic.Width+1, bandLead, 0)

	y := b.grid.CropY
	pic.CropX, pic.CropY = b.grid.CropX, y-top+bandLead
	pic.CropW = b.grid.CropW

	b.canvas.draw(pic, nil, max(from-y, 0), min(to-y, b.grid.CropH))

	pic.CropX, pic.CropY = 0, pic.Height-bandLead
	blit(b.lead, pic, b.g, 0, pic.Width+1, bandLead, 0)
}
