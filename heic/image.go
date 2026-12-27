package heic

import (
	"image"
	"image/color"

	"github.com/gen2brain/h265/hevc"
)

func colorModelFor(f *file, it *item) color.Model {
	if p := f.meta.prop(it, "hvcC"); p != nil && p.hvcC != nil && p.hvcC.BitDepthLuma > 8 {
		return color.NRGBA64Model
	}

	return color.NRGBAModel
}

// colorInfo is the color description of an item. The sequence declares one in
// its video usability information and a colr box replaces it whole, which is
// how ISO/IEC 23008-12 resolves the two.
func (f *file) colorInfo(it *item, pic *hevc.Picture) ColorInfo {
	ci := ColorInfo{Matrix: mcUnspec, Primaries: 2, Transfer: 2}

	if pic != nil {
		ci = ColorInfo{
			Primaries: pic.ColorPrimaries,
			Transfer:  pic.ColorTransfer,
			Matrix:    pic.ColorMatrix,
			FullRange: pic.FullRange,
		}
	}

	if f.meta == nil || it == nil {
		return ci
	}

	nclx, icc := f.colr(it)

	// A grid without a description of its own takes its first tile's, as
	// libheif reads it.
	if it.typ == "grid" && (nclx == nil || icc == nil) {
		if tiles := f.meta.refsTo("dimg", it.id); len(tiles) > 0 {
			tileNCLX, tileICC := f.colr(f.meta.items[tiles[0]])

			if nclx == nil {
				nclx = tileNCLX
			}

			if icc == nil {
				icc = tileICC
			}
		}
	}

	if nclx != nil {
		ci.Primaries = nclx.primaries
		ci.Transfer = nclx.transfer
		ci.Matrix = nclx.matrix
		ci.FullRange = nclx.fullRange || f.autoCorrect && pic != nil && pic.FullRange
	}

	ci.ICCP = icc

	return ci
}

// colr reads an item's color boxes. 23008-12 lets a picture carry an nclx
// description and an ICC profile at once, in a colr box each.
func (f *file) colr(it *item) (*colorInfo, []byte) {
	if it == nil {
		return nil, nil
	}

	var (
		nclx *colorInfo
		icc  []byte
	)

	for _, ip := range it.props {
		if ip.idx >= len(f.meta.props) {
			continue
		}

		c := f.meta.props[ip.idx].colr
		if c == nil {
			continue
		}

		if c.hasNCLX {
			nclx = c
		}

		if c.icc != nil {
			icc = c.icc
		}
	}

	return nclx, icc
}

// planar wraps the decoded planes without converting them, which is what the
// bitstream already holds.
func planar(pic, alpha *hevc.Picture) (image.Image, bool) {
	if pic.BitDepth != 8 {
		return nil, false
	}

	y, cb, cr := views(pic)
	rect := image.Rect(0, 0, pic.CropW, pic.CropH)

	if pic.ChromaFormat == 0 {
		if alpha != nil {
			return nil, false
		}

		return &image.Gray{Pix: y.p8, Stride: y.stride, Rect: rect}, true
	}

	var ratio image.YCbCrSubsampleRatio

	switch pic.ChromaFormat {
	case 1:
		ratio = image.YCbCrSubsampleRatio420
	case 2:
		ratio = image.YCbCrSubsampleRatio422
	case 3:
		ratio = image.YCbCrSubsampleRatio444
	default:
		return nil, false
	}

	yc := image.YCbCr{
		Y: y.p8, Cb: cb.p8, Cr: cr.p8,
		YStride: y.stride, CStride: cb.stride,
		SubsampleRatio: ratio, Rect: rect,
	}

	if alpha == nil {
		return &yc, true
	}

	if alpha.BitDepth != 8 || alpha.ChromaFormat != 0 {
		return nil, false
	}

	ay, _, _ := views(alpha)
	if ay.w != pic.CropW || ay.h != pic.CropH {
		return nil, false
	}

	return &image.NYCbCrA{YCbCr: yc, A: ay.p8, AStride: ay.stride}, true
}

// rowConverter converts pictures of one format and width to RGB.
type rowConverter struct {
	cs, as    *colorState
	outDepth  int
	rgb, aRow []uint16
	pix       []uint8
}

// newRowConverter takes the format from pic and alpha and leaves their planes.
func newRowConverter(pic, alpha *hevc.Picture, ci ColorInfo) (*rowConverter, error) {
	outDepth := 8
	if pic.BitDepth > 8 {
		outDepth = 16
	}

	cs := newColorState(pic, ci, outDepth)
	if cs.unsupported {
		return nil, ErrUnsupported
	}

	w := pic.CropW

	cs.prepare(w)

	if cs.fastRow(outDepth) {
		cs.consts = cs.rowConsts()

		if outDepth == 8 {
			cs.row = rowFn(cs.ssHor)
		} else {
			cs.row16 = rowFn16(cs.ssHor)
		}
	}

	var as *colorState

	if alpha != nil {
		if alpha.CropW != w || alpha.CropH != pic.CropH {
			return nil, ErrUnsupported
		}

		as = alphaState(alpha, outDepth, true)
		as.prepare(w)
	}

	rgb := make([]uint16, 3*w)
	aRow := make([]uint16, w)

	if as == nil {
		for x := range aRow {
			aRow[x] = uint16(cs.outMax)
		}
	}

	return &rowConverter{cs: cs, as: as, outDepth: outDepth, rgb: rgb, aRow: aRow}, nil
}

// convert returns the pixels of pic, which last until the next call.
func (c *rowConverter) convert(pic, alpha *hevc.Picture) []uint8 {
	cs, as, rgb, aRow := c.cs, c.as, c.rgb, c.aRow

	y, cb, cr := views(pic)
	w, h := y.w, y.h
	size := c.outDepth / 2

	if n := w * h * size; cap(c.pix) < n {
		c.pix = make([]uint8, n)
	}

	var av planeView

	if as != nil {
		// An auxiliary alpha image carries its values in the luma channel, so
		// chroma planes are padding whatever the file codes them as.
		av, _, _ = views(alpha)
	}

	if c.outDepth == 8 {
		dst := &image.NRGBA{Pix: c.pix, Stride: w * size}

		if cs.row != nil {
			ab := make([]uint8, w)
			for i := range ab {
				ab[i] = 0xff
			}

			for row := range h {
				if as != nil {
					as.alphaRow(av, row, w, aRow)

					for i, v := range aRow {
						ab[i] = uint8(v)
					}
				}

				u0, u1, v0, v1 := cs.rowPlanes(cb, cr, row, w, h)
				cs.row(dst.Pix[row*dst.Stride:], cs.lumaRowF(y, row, w),
					u0, u1, v0, v1, ab, w, &cs.consts)
			}

			return dst.Pix
		}

		for row := range h {
			cs.rgbRow(y, cb, cr, row, rgb)

			if as != nil {
				as.alphaRow(av, row, w, aRow)
			}

			o := row * dst.Stride
			for x := range w {
				dst.Pix[o] = uint8(rgb[3*x])
				dst.Pix[o+1] = uint8(rgb[3*x+1])
				dst.Pix[o+2] = uint8(rgb[3*x+2])
				dst.Pix[o+3] = uint8(aRow[x])
				o += 4
			}
		}

		return dst.Pix
	}

	dst := &image.NRGBA64{Pix: c.pix, Stride: w * size}

	if cs.row16 != nil {
		for row := range h {
			if as != nil {
				as.alphaRow(av, row, w, aRow)
			}

			u0, u1, v0, v1 := cs.rowPlanes(cb, cr, row, w, h)
			cs.row16(dst.Pix[row*dst.Stride:], cs.lumaRowF(y, row, w),
				u0, u1, v0, v1, aRow, w, &cs.consts)
		}

		return dst.Pix
	}

	for row := range h {
		cs.rgbRow(y, cb, cr, row, rgb)

		if as != nil {
			as.alphaRow(av, row, w, aRow)
		}

		o := row * dst.Stride
		for x := range w {
			r, g, b, a := rgb[3*x], rgb[3*x+1], rgb[3*x+2], aRow[x]

			dst.Pix[o] = uint8(r >> 8)
			dst.Pix[o+1] = uint8(r)
			dst.Pix[o+2] = uint8(g >> 8)
			dst.Pix[o+3] = uint8(g)
			dst.Pix[o+4] = uint8(b >> 8)
			dst.Pix[o+5] = uint8(b)
			dst.Pix[o+6] = uint8(a >> 8)
			dst.Pix[o+7] = uint8(a)
			o += 8
		}
	}

	return dst.Pix
}
