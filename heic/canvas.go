package heic

import (
	"image"

	"github.com/gen2brain/h265/hevc"
)

// stripRows is how much of a picture is converted at a time, few enough rows
// to stay in the cache until they are copied out.
const stripRows = 64

// canvas is the image returned, which a picture is converted into a strip at a
// time with every pixel going straight to where the transforms put it.
type canvas struct {
	rows   *rowConverter
	layout layout
	// h is the height of the picture, and size the bytes of a pixel.
	h, size int
	pix     []uint8
}

// newCanvas takes the format of pic and alpha and leaves their planes.
func (f *file) newCanvas(it *item, pic, alpha *hevc.Picture, ci ColorInfo,
	o Options, clapped bool,
) (*canvas, error) {
	rows, err := newRowConverter(pic, alpha, ci)
	if err != nil {
		return nil, err
	}

	l, err := f.layout(it, pic, o, clapped)
	if err != nil {
		return nil, err
	}

	size := rows.outDepth / 2

	return &canvas{
		rows: rows, layout: l, h: pic.CropH, size: size,
		pix: make([]uint8, l.w*l.h*size),
	}, nil
}

func (c *canvas) image() image.Image {
	stride, rect := c.layout.w*c.size, image.Rect(0, 0, c.layout.w, c.layout.h)
	if c.size == 4 {
		return &image.NRGBA{Pix: c.pix, Stride: stride, Rect: rect}
	}

	return &image.NRGBA64{Pix: c.pix, Stride: stride, Rect: rect}
}

// draw converts the rows from up to to. A strip takes in up to two rows above
// it and one below, for the chroma it interpolates against. The crop of both
// pictures moves with it.
func (c *canvas) draw(pic, alpha *hevc.Picture, from, to int) {
	l := &c.layout
	from, to = max(from, l.crop.Min.Y), min(to, l.crop.Max.Y)

	top, alphaTop := pic.CropY, 0
	if alpha != nil {
		alphaTop = alpha.CropY
	}

	stride := pic.CropW * c.size
	step := (l.stepX.Y*l.w + l.stepX.X) * c.size

	for ; from < to; from += stripRows {
		end := min(from+stripRows, to)

		// The strip begins on an even row, as the picture does.
		first, last := max((from-1)&^1, 0), min(end+1, c.h)

		pic.CropY, pic.CropH = top+first, last-first
		if alpha != nil {
			alpha.CropY, alpha.CropH = alphaTop+first, last-first
		}

		pix := c.rows.convert(pic, alpha)

		for y := from; y < end; y++ {
			at := l.origin.Add(l.stepY.Mul(y - l.crop.Min.Y))
			row := pix[(y-first)*stride:][l.crop.Min.X*c.size : l.crop.Max.X*c.size]

			c.put(row, (at.Y*l.w+at.X)*c.size, step)
		}
	}
}

// put writes the pixels of a row from offset o on, step bytes apart.
func (c *canvas) put(row []uint8, o, step int) {
	if step == c.size {
		copy(c.pix[o:], row)

		return
	}

	for ; len(row) != 0; row, o = row[c.size:], o+step {
		copy(c.pix[o:o+c.size], row)
	}
}

// toImage converts a picture and its alpha and applies the transforms of the
// item it came from, which may be nil.
func (f *file) toImage(it *item, pic, alpha *hevc.Picture, ci ColorInfo,
	o Options, clapped bool,
) (image.Image, error) {
	if o.ToYCbCr {
		if img, ok := planar(pic, alpha); ok {
			l, err := f.layout(it, pic, o, clapped)
			if l.transforms {
				return nil, ErrUnsupported
			}

			return img, err
		}
	}

	if y, _, _ := views(pic); !y.valid() {
		return nil, ErrInvalid
	}

	c, err := f.newCanvas(it, pic, alpha, ci, o, clapped)
	if err != nil {
		return nil, err
	}

	c.draw(pic, alpha, 0, pic.CropH)

	return c.image(), nil
}
