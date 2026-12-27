package heic

import (
	"image"

	"github.com/gen2brain/h265/hevc"
)

// layout is where a decoded picture goes in the image returned: the part of it
// that is kept, the size of the image, and there the position of the first
// pixel kept with the steps along the picture's rows and columns.
type layout struct {
	crop                 image.Rectangle
	w, h                 int
	origin, stepX, stepY image.Point
	// transforms reports an item that asks for one, if only to no effect.
	transforms bool
}

func newLayout(w, h int) layout {
	return layout{
		crop: image.Rect(0, 0, w, h), w: w, h: h,
		stepX: image.Pt(1, 0), stepY: image.Pt(0, 1),
	}
}

// rotate turns the image anti-clockwise by angle quarter turns.
func (l *layout) rotate(angle int) {
	for range angle {
		l.origin = image.Pt(l.origin.Y, l.w-1-l.origin.X)
		l.stepX = image.Pt(l.stepX.Y, -l.stepX.X)
		l.stepY = image.Pt(l.stepY.Y, -l.stepY.X)
		l.w, l.h = l.h, l.w
	}
}

func (l *layout) mirror(axis int) {
	if axis == 0 {
		l.origin.Y = l.h - 1 - l.origin.Y
		l.stepX.Y, l.stepY.Y = -l.stepX.Y, -l.stepY.Y

		return
	}

	l.origin.X = l.w - 1 - l.origin.X
	l.stepX.X, l.stepY.X = -l.stepX.X, -l.stepY.X
}

// cropRect derives the clean aperture rectangle, in fractions throughout.
func cropRect(clap *[8]uint32, w, h int) (int, int, int, int, bool) {
	widthN, widthD := int64(int32(clap[0])), int64(int32(clap[1]))
	heightN, heightD := int64(int32(clap[2])), int64(int32(clap[3]))
	horizN, horizD := int64(int32(clap[4])), int64(int32(clap[5]))
	vertN, vertD := int64(int32(clap[6])), int64(int32(clap[7]))

	if widthD <= 0 || heightD <= 0 || horizD <= 0 || vertD <= 0 ||
		widthN < 0 || heightN < 0 {
		return 0, 0, 0, 0, false
	}
	if widthN%widthD != 0 || heightN%heightD != 0 {
		return 0, 0, 0, 0, false
	}
	clapW, clapH := widthN/widthD, heightN/heightD

	numX := int64(w)*horizD + 2*horizN - clapW*horizD
	denX := 2 * horizD
	numY := int64(h)*vertD + 2*vertN - clapH*vertD
	denY := 2 * vertD
	if numX%denX != 0 || numY%denY != 0 {
		return 0, 0, 0, 0, false
	}
	x, y := numX/denX, numY/denY

	if x < 0 || y < 0 || clapW <= 0 || clapH <= 0 ||
		x+clapW > int64(w) || y+clapH > int64(h) {
		return 0, 0, 0, 0, false
	}

	return int(x), int(y), int(clapW), int(clapH), true
}

// layout applies the clap, irot and imir properties of an item to its picture
// in that order, per MIAF 7.3.6.7, skipping an aperture already applied by
// clip. Without AutoRotate, or an item, the picture stays as it is.
func (f *file) layout(it *item, pic *hevc.Picture, o Options, clapped bool) (layout, error) {
	l := newLayout(pic.CropW, pic.CropH)

	if !o.AutoRotate || it == nil {
		return l, nil
	}

	clap := f.meta.prop(it, "clap")
	if clapped {
		clap = nil
	}

	irot := f.meta.prop(it, "irot")
	imir := f.meta.prop(it, "imir")

	l.transforms = clap != nil || irot != nil || imir != nil

	if clap != nil {
		x, y, cw, ch, ok := cropRect(&clap.clap, l.w, l.h)
		if !ok {
			return l, ErrInvalid
		}

		l = newLayout(cw, ch)
		l.crop = image.Rect(x, y, x+cw, y+ch)
		l.transforms = true
	}

	if irot != nil {
		l.rotate(int(irot.angle))
	}

	if imir != nil {
		l.mirror(int(imir.axis))
	}

	return l, nil
}
