package heic

import (
	"bytes"
	"fmt"
	"image"
	"testing"

	"github.com/gen2brain/h265/hevc"
)

// transformed parses data and gives its primary item more properties.
func transformed(tb testing.TB, data []byte, props ...property) *file {
	tb.Helper()

	f, err := parse(memSource(data))
	if err != nil {
		tb.Fatal(err)
	}

	it := f.meta.items[f.meta.primary]

	for _, p := range props {
		it.props = append(it.props, itemProp{idx: len(f.meta.props)})
		f.meta.props = append(f.meta.props, p)
	}

	return f
}

// decodeReference converts the primary item in one piece and transforms it a
// pixel at a time, in the order of MIAF 7.3.6.7.
func decodeReference(t *testing.T, f *file) ([]uint8, image.Point) {
	t.Helper()

	it, err := f.primary()
	if err != nil {
		t.Fatal(err)
	}

	pic, err := f.decodeImage(it)
	if err != nil {
		t.Fatal(err)
	}

	clapped := f.clip(it, pic)

	c, err := newRowConverter(pic, nil, f.colorInfo(it, pic))
	if err != nil {
		t.Fatal(err)
	}

	src, w, h, size := c.convert(pic, nil), pic.CropW, pic.CropH, c.outDepth/2
	at := func(x, y int) image.Point { return image.Pt(x, y) }

	if p := f.meta.prop(it, "clap"); p != nil && !clapped {
		x0, y0, cw, ch, ok := cropRect(&p.clap, w, h)
		if !ok {
			t.Fatal("bad aperture")
		}

		w, h = cw, ch
		at = func(x, y int) image.Point { return image.Pt(x0+x, y0+y) }
	}

	if p := f.meta.prop(it, "irot"); p != nil {
		for range p.angle {
			from, right := at, w-1
			at = func(x, y int) image.Point { return from(right-y, x) }
			w, h = h, w
		}
	}

	if p := f.meta.prop(it, "imir"); p != nil {
		from, right, bottom := at, w-1, h-1
		if p.axis == 0 {
			at = func(x, y int) image.Point { return from(x, bottom-y) }
		} else {
			at = func(x, y int) image.Point { return from(right-x, y) }
		}
	}

	var out []uint8

	for y := range h {
		for x := range w {
			p := at(x, y)
			out = append(out, src[(p.Y*pic.CropW+p.X)*size:][:size]...)
		}
	}

	return out, image.Pt(w, h)
}

// aperture is a clap property that keeps 70 by 81 pixels from x, y on.
func aperture(w, h, x, y int) property {
	const cw, ch = 70, 81

	return property{typ: "clap", clap: [8]uint32{
		cw, 1, ch, 1, uint32(2*x + cw - w), 2, uint32(2*y + ch - h), 2,
	}}
}

// TestDecodeTransforms holds pictures and grids to the same ones converted in
// one piece and transformed afterwards.
func TestDecodeTransforms(t *testing.T) {
	for _, size := range [][2]int{{200, 150}, {131, 129}} {
		// One falls on the chroma grid and the other does not.
		even, odd := aperture(size[0], size[1], 20, 34), aperture(size[0], size[1], 21, 35)

		transforms := [][]property{nil, {even}, {odd}, {odd, {typ: "irot", angle: 1}, {typ: "imir"}}}

		for angle := range uint8(4) {
			transforms = append(transforms, []property{{typ: "irot", angle: angle}},
				[]property{{typ: "irot", angle: angle}, {typ: "imir", axis: angle & 1}})
		}

		src := gridSourceImage(size[0], size[1])
		for i := range src.Rect.Dx() * src.Rect.Dy() {
			src.Pix[4*i+3] = 0xff
		}

		for _, chroma := range []ChromaFormat{Chroma420, Chroma422, Chroma444, ChromaGray} {
			for _, depth := range []int{8, 10} {
				for _, tile := range []int{0, 64, 128} {
					if tile == 0 && size[0]%2 != 0 {
						// A lone picture of an odd size has an aperture already.
						continue
					}

					data, err := encodeToBytes(src, EncodeOptions{Chroma: chroma, BitDepth: depth, Tile: tile})
					if err != nil {
						t.Fatal(err)
					}

					for i, props := range transforms {
						name := fmt.Sprintf("%dx%d/chroma%d/%dbit/tile%d/%d", size[0], size[1], chroma, depth, tile, i)

						want, bounds := decodeReference(t, transformed(t, data, props...))

						for _, threads := range []int{1, 4} {
							f := transformed(t, data, props...)
							f.threads = threads

							img, _, err := f.decodeStill(Options{AutoRotate: true})
							if err != nil {
								t.Fatalf("%s: %v", name, err)
							}

							if img.Bounds() != (image.Rectangle{Max: bounds}) {
								t.Errorf("%s: bounds = %v, want %v", name, img.Bounds(), bounds)
							}

							if !bytes.Equal(pixOf(t, img), want) {
								t.Errorf("%s: pixels differ with %d threads", name, threads)
							}
						}
					}
				}
			}
		}
	}
}

// TestDecodeFlatGrid decodes a row of tiles that are taller than the picture,
// which bounds what is held of them.
func TestDecodeFlatGrid(t *testing.T) {
	for _, height := range []int{1, 2, 15, 16, 63} {
		src := gridSourceImage(300, height)
		for i := range src.Rect.Dx() * src.Rect.Dy() {
			src.Pix[4*i+3] = 0xff
		}

		data, err := encodeToBytes(src, EncodeOptions{Tile: 128})
		if err != nil {
			t.Fatal(err)
		}

		for angle := range uint8(2) {
			turn := property{typ: "irot", angle: angle}
			want, bounds := decodeReference(t, transformed(t, data, turn))

			img, _, err := transformed(t, data, turn).decodeStill(Options{AutoRotate: true})
			if err != nil {
				t.Fatal(err)
			}

			if img.Bounds().Size() != bounds || !bytes.Equal(pixOf(t, img), want) {
				t.Errorf("height %d, irot %d: picture differs", height, angle)
			}
		}
	}

	b := &bands{g: gridInfo{rows: 1, cols: 3, w: 300, h: 15}, tileH: 128, open: map[int]*band{}}
	if h := b.at(0, &hevc.Picture{ChromaFormat: 1, BitDepth: 8}).pic.Height; h > 15+bandLead {
		t.Errorf("the band has %d rows for a picture of 15", h)
	}
}

func BenchmarkDecodeGrid(b *testing.B) {
	const width, height = 2048, 1536

	src := image.NewYCbCr(image.Rect(0, 0, width, height), image.YCbCrSubsampleRatio420)
	for i := range src.Y {
		src.Y[i] = byte(i/width + i%width/8)
	}

	data, err := encodeToBytes(src, EncodeOptions{Tile: 512})
	if err != nil {
		b.Fatal(err)
	}

	for angle := range uint8(2) {
		b.Run(fmt.Sprintf("irot%d", angle), func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(width * height)

			for b.Loop() {
				f := transformed(b, data, property{typ: "irot", angle: angle})
				f.threads = 1

				if _, _, err := f.decodeStill(Options{AutoRotate: true}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
