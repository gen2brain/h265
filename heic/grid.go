package heic

import (
	"sync"
	"sync/atomic"

	"github.com/gen2brain/h265/hevc"
)

type gridInfo struct {
	rows, cols int
	w, h       int
}

func parseGrid(b []byte) (gridInfo, error) {
	r := &reader{b: b}
	r.u8()

	flags := r.u8()

	var g gridInfo

	g.rows = int(r.u8()) + 1
	g.cols = int(r.u8()) + 1

	if flags&1 != 0 {
		g.w, g.h = int(r.u32()), int(r.u32())
	} else {
		g.w, g.h = int(r.u16()), int(r.u16())
	}

	if r.err || g.w == 0 || g.h == 0 {
		return g, ErrInvalid
	}

	return g, nil
}

func (f *file) gridOf(it *item) (gridInfo, []uint32, error) {
	data, err := f.meta.data(it, f.src)
	if err != nil {
		return gridInfo{}, nil, err
	}

	g, err := parseGrid(data)
	if err != nil {
		return gridInfo{}, nil, err
	}

	tiles := f.meta.refsTo("dimg", it.id)
	if len(tiles) != g.rows*g.cols {
		return gridInfo{}, nil, ErrInvalid
	}

	return g, tiles, nil
}

// decodeImage decodes an item, stitching the tiles first when it is a grid.
func (f *file) decodeImage(it *item) (*hevc.Picture, error) {
	if it.unsupported {
		return nil, ErrUnsupported
	}

	if it.typ != "grid" {
		var dec itemDecoder

		return f.decodeItem(dec.use(f.workers(0)), it)
	}

	return f.decodeGrid(it, nil)
}

// decodeGrid stitches the tiles of a grid, or hands them to the bands.
func (f *file) decodeGrid(it *item, b *bands) (*hevc.Picture, error) {
	g, tiles, err := f.gridOf(it)
	if err != nil {
		return nil, err
	}

	if n := f.limit(); n > 0 && g.w*g.h > n {
		return nil, ErrUnsupported
	}

	return f.decodeTiles(g, tiles, b)
}

// decodeTiles decodes the tiles and copies each into its place in the output,
// or into the bands when it is given them.
func (f *file) decodeTiles(g gridInfo, tiles []uint32, b *bands) (*hevc.Picture, error) {
	if len(tiles) == 0 {
		return nil, ErrInvalid
	}

	var (
		out    *hevc.Picture
		tw, th int
		ready  = make(chan struct{})
		next   atomic.Int64
		fail   atomic.Pointer[error]
		wg     sync.WaitGroup
	)

	place := func(p *hevc.Picture, i int) {
		if b != nil {
			b.place(p, i)
		} else {
			blit(out, p, g, i, tw, th, 0)
		}
	}

	setErr := func(err error) { fail.CompareAndSwap(nil, &err) }

	next.Store(1)

	// The tiles already spread across the budget, so each one's wavefront
	// takes only what is left over rather than multiplying it.
	tileWorkers := f.workers(len(tiles))
	perTile := max(f.workers(0)/tileWorkers, 1)

	for range tileWorkers - 1 {
		wg.Add(1)

		go func() {
			defer wg.Done()

			var dec itemDecoder

			dec.use(perTile)

			for {
				i := int(next.Add(1)) - 1
				if i >= len(tiles) || fail.Load() != nil {
					return
				}

				p, err := f.decodeTile(&dec, tiles[i])
				if err != nil {
					setErr(err)

					return
				}

				<-ready

				if fail.Load() != nil {
					p.Release()

					return
				}

				if p.CropW != tw || p.CropH != th ||
					p.ChromaFormat != out.ChromaFormat || p.BitDepth != out.BitDepth {
					p.Release()
					setErr(ErrInvalid)

					return
				}

				place(p, i)
				p.Release()
			}
		}()
	}

	var dec itemDecoder

	dec.use(perTile)

	func() {
		defer close(ready)

		p, err := f.decodeTile(&dec, tiles[0])
		if err != nil {
			setErr(err)

			return
		}

		defer p.Release()

		// 23008-12 6.6.2.3.1 has the tiles cover the canvas, and MIAF
		// 7.3.11.4.2 has the last row and column overlap it.
		tw, th = p.CropW, p.CropH
		if tw*g.cols < g.w || th*g.rows < g.h || (g.cols-1)*tw >= g.w || (g.rows-1)*th >= g.h {
			setErr(ErrInvalid)

			return
		}

		if b == nil {
			out = newGrid(p, g)
		} else if out, err = b.begin(p, g); err != nil {
			setErr(err)

			return
		}

		place(p, 0)
	}()

	for fail.Load() == nil {
		i := int(next.Add(1)) - 1
		if i >= len(tiles) {
			break
		}

		p, err := f.decodeTile(&dec, tiles[i])
		if err != nil {
			setErr(err)

			break
		}

		if p.CropW != tw || p.CropH != th ||
			p.ChromaFormat != out.ChromaFormat || p.BitDepth != out.BitDepth {
			p.Release()
			setErr(ErrInvalid)

			break
		}

		place(p, i)
		p.Release()
	}

	wg.Wait()

	if err := fail.Load(); err != nil {
		return nil, *err
	}

	return out, nil
}

func (f *file) decodeTile(dec *itemDecoder, id uint32) (*hevc.Picture, error) {
	t := f.meta.items[id]
	if t == nil {
		return nil, ErrInvalid
	}

	return f.decodeItem(dec, t)
}

// newGrid allocates the stitched picture, which may be smaller than the tiles
// cover.
func newGrid(first *hevc.Picture, g gridInfo) *hevc.Picture {
	sw, sh := subsampling(first.ChromaFormat)

	out := &hevc.Picture{
		Width:        g.w,
		Height:       g.h,
		CropW:        g.w,
		CropH:        g.h,
		ChromaFormat: first.ChromaFormat,
		BitDepth:     first.BitDepth,
		StrideY:      g.w,

		// The tiles' color description, which is the grid's unless a colr
		// box replaces it.
		ColorPrimaries: first.ColorPrimaries,
		ColorTransfer:  first.ColorTransfer,
		ColorMatrix:    first.ColorMatrix,
		FullRange:      first.FullRange,
	}

	if first.ChromaFormat != 0 {
		out.WidthC = (g.w + sw - 1) / sw
		out.HeightC = (g.h + sh - 1) / sh
		out.StrideC = out.WidthC
	}

	if first.BitDepth > 8 {
		out.Y16 = make([]uint16, out.StrideY*g.h)
		out.Cb16 = make([]uint16, out.StrideC*out.HeightC)
		out.Cr16 = make([]uint16, out.StrideC*out.HeightC)

		return out
	}

	out.Y = make([]uint8, out.StrideY*g.h)
	out.Cb = make([]uint8, out.StrideC*out.HeightC)
	out.Cr = make([]uint8, out.StrideC*out.HeightC)

	return out
}

func subsampling(chromaFormat int) (int, int) {
	switch chromaFormat {
	case 1:
		return 2, 2
	case 2:
		return 2, 1
	}

	return 1, 1
}

// blit copies tile i of the grid into its place in out, which begins at row
// top of it.
func blit(out, p *hevc.Picture, g gridInfo, i, tw, th, top int) {
	sw, sh := subsampling(out.ChromaFormat)
	row, col := i/g.cols, i%g.cols

	for pl := range 3 {
		sx, sy := col*tw, row*th-top
		cw, ch := tw, th
		ow, oh := out.Width, out.Height
		ss, ds := p.StrideY, out.StrideY
		sox, soy := p.CropX, p.CropY

		if pl != 0 {
			if out.ChromaFormat == 0 {
				return
			}

			sx, sy = sx/sw, sy/sh
			cw, ch = cw/sw, ch/sh
			ow, oh = out.WidthC, out.HeightC
			ss, ds = p.StrideC, out.StrideC
			sox, soy = sox/sw, soy/sh
		}

		cw = min(cw, ow-sx)
		ch = min(ch, oh-sy)

		if cw <= 0 || ch <= 0 {
			continue
		}

		if out.BitDepth > 8 {
			src, dst := planes16(p, out, pl)
			for y := range ch {
				copy(dst[(sy+y)*ds+sx:][:cw], src[(soy+y)*ss+sox:][:cw])
			}

			continue
		}

		src, dst := planes8(p, out, pl)
		for y := range ch {
			copy(dst[(sy+y)*ds+sx:][:cw], src[(soy+y)*ss+sox:][:cw])
		}
	}
}

func planes8(src, dst *hevc.Picture, pl int) ([]uint8, []uint8) {
	switch pl {
	case 0:
		return src.Y, dst.Y
	case 1:
		return src.Cb, dst.Cb
	default:
		return src.Cr, dst.Cr
	}
}

func planes16(src, dst *hevc.Picture, pl int) ([]uint16, []uint16) {
	switch pl {
	case 0:
		return src.Y16, dst.Y16
	case 1:
		return src.Cb16, dst.Cb16
	default:
		return src.Cr16, dst.Cr16
	}
}

// gridAlpha assembles a grid's alpha from the auxiliary items on its tiles.
func (f *file) gridAlpha(it *item) (*hevc.Picture, error) {
	g, tiles, err := f.gridOf(it)
	if err != nil {
		return nil, err
	}

	alpha := make([]uint32, len(tiles))

	for i, id := range tiles {
		a := f.alphaOf(id)
		if a == nil {
			return nil, nil
		}

		alpha[i] = a.id
	}

	return f.decodeTiles(g, alpha, nil)
}
