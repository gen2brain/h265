package heic

import (
	"bytes"
	"crypto/md5"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"github.com/gen2brain/h265/hevc"
)

func testdataFiles(t *testing.T) []string {
	t.Helper()

	files, err := filepath.Glob(filepath.Join("testdata", "*.heic"))
	if err != nil {
		t.Fatal(err)
	}

	if len(files) == 0 {
		t.Skip("no test files")
	}

	return files
}

func mustRead(t *testing.T, name string) []byte {
	t.Helper()

	b, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}

	return b
}

func TestEncodeFlatExtremes(t *testing.T) {
	for _, v := range []uint8{0, 255} {
		src := image.NewNRGBA(image.Rect(0, 0, 64, 64))
		draw.Draw(src, src.Bounds(), image.NewUniform(color.NRGBA{v, v, v, 255}), image.Point{}, draw.Src)
		// Force an alpha plane with an opaque first block.
		src.SetNRGBA(63, 63, color.NRGBA{v, v, v, 128})
		data, err := encodeToBytes(src)
		if err != nil {
			t.Fatal(err)
		}
		img, err := Decode(bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		for y := range 32 {
			for x := range 32 {
				got := color.NRGBAModel.Convert(img.At(x, y)).(color.NRGBA)
				if got != (color.NRGBA{v, v, v, 255}) {
					t.Fatalf("flat %d encoded as %v at %d,%d", v, got, x, y)
				}
			}
		}
	}
}

func TestEncode(t *testing.T) {
	src := image.NewYCbCr(image.Rect(0, 0, 32, 32), image.YCbCrSubsampleRatio420)
	for i := range src.Y {
		src.Y[i] = byte(i*17 + i/13)
	}
	for i := range src.Cb {
		src.Cb[i] = byte(i*29 + 7)
		src.Cr[i] = byte(i*43 + 11)
	}

	data, err := encodeToBytes(src, EncodeOptions{Lossless: true})
	if err != nil {
		t.Fatal(err)
	}

	img, err := Decode(bytes.NewReader(data), Options{ToYCbCr: true})
	if err != nil {
		t.Fatal(err)
	}

	got, ok := img.(*image.YCbCr)
	if !ok {
		t.Fatalf("image = %T", img)
	}
	if !samePlanes(got, src) {
		t.Fatal("encoded planes differ")
	}

	lossy, err := encodeToBytes(src)
	if err != nil {
		t.Fatal(err)
	}
	if len(lossy) >= len(data) {
		t.Fatalf("lossy = %d bytes, lossless = %d", len(lossy), len(data))
	}

	worse, err := encodeToBytes(src, EncodeOptions{Quality: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(worse) >= len(lossy) {
		t.Fatalf("quality 10 = %d bytes, quality %d = %d", len(worse), DefaultQuality, len(lossy))
	}

	if _, err := Decode(bytes.NewReader(lossy)); err != nil {
		t.Fatal(err)
	}

	// A picture the coding tree cannot fill is padded and cropped back by the
	// conformance window, so what comes out is the size that went in.
	for _, size := range [][2]int{{18, 18}, {50, 34}, {130, 98}, {51, 35}, {33, 16}} {
		odd := image.NewYCbCr(image.Rect(0, 0, size[0], size[1]), image.YCbCrSubsampleRatio420)
		for i := range odd.Y {
			odd.Y[i] = byte(i * 7)
		}

		for i := range odd.Cb {
			odd.Cb[i] = byte(i * 11)
			odd.Cr[i] = byte(i * 13)
		}

		b, err := encodeToBytes(odd, EncodeOptions{Lossless: true})
		if err != nil {
			t.Fatalf("%v: %v", size, err)
		}

		img, err := Decode(bytes.NewReader(b), Options{ToYCbCr: true})
		if err != nil {
			t.Fatalf("%v: %v", size, err)
		}

		got, ok := img.(*image.YCbCr)
		if !ok {
			t.Fatalf("%v: image = %T", size, img)
		}

		if got.Rect != odd.Rect {
			t.Fatalf("%v: bounds = %v", size, got.Rect)
		}

		if !samePlanes(got, odd) {
			t.Fatalf("%v: planes differ", size)
		}

		rotated, err := Decode(bytes.NewReader(b), Options{AutoRotate: true})
		if err != nil {
			t.Fatalf("%v: AutoRotate: %v", size, err)
		}

		if rotated.Bounds() != odd.Rect {
			t.Fatalf("%v: AutoRotate bounds = %v", size, rotated.Bounds())
		}

		f, err := parse(memSource(b))
		if err != nil {
			t.Fatal(err)
		}

		it, err := f.primary()
		if err != nil {
			t.Fatal(err)
		}

		stored := [2]int{roundUp(size[0], 2), roundUp(size[1], 2)}

		if p := f.meta.prop(it, "ispe"); int(p.w) != stored[0] || int(p.h) != stored[1] {
			t.Fatalf("%v: ispe = %dx%d, want %v", size, p.w, p.h, stored)
		}

		clap := f.meta.prop(it, "clap")
		if (clap != nil) != (stored != size) {
			t.Fatalf("%v: clap present = %v", size, clap != nil)
		}

		if clap != nil {
			x, y, w, h, ok := cropRect(&clap.clap, stored[0], stored[1])
			if !ok || x != 0 || y != 0 || w != size[0] || h != size[1] {
				t.Fatalf("%v: clap = %d,%d %dx%d ok=%v", size, x, y, w, h, ok)
			}
		}
	}
}

// TestEncodeConverts codes images the encoder does not take natively. An odd
// dimension is stored with a repeated edge that a clean aperture takes back
// off, so what comes out is still the size that went in.
func TestEncodeConverts(t *testing.T) {
	sizes := [][2]int{{18, 18}, {51, 35}, {33, 16}, {2, 3}}

	for _, size := range sizes {
		w, h := size[0], size[1]
		r := image.Rect(0, 0, w, h)

		rgba := image.NewRGBA(r)
		nrgba := image.NewNRGBA(r)
		gray := image.NewGray(r)
		full := image.NewYCbCr(r, image.YCbCrSubsampleRatio444)
		wide := image.NewYCbCr(r, image.YCbCrSubsampleRatio422)

		for y := range h {
			for x := range w {
				red, green, blue := byte(x*5), byte(y*7), byte(x+y)
				o := rgba.PixOffset(x, y)
				rgba.Pix[o], rgba.Pix[o+1], rgba.Pix[o+2], rgba.Pix[o+3] = red, green, blue, 255
				o = nrgba.PixOffset(x, y)
				nrgba.Pix[o], nrgba.Pix[o+1], nrgba.Pix[o+2], nrgba.Pix[o+3] = red, green, blue, 255
				gray.Pix[gray.PixOffset(x, y)] = red
				full.Y[full.YOffset(x, y)] = red
				full.Cb[full.COffset(x, y)] = green
				full.Cr[full.COffset(x, y)] = blue
				wide.Y[wide.YOffset(x, y)] = red
				wide.Cb[wide.COffset(x, y)] = green
				wide.Cr[wide.COffset(x, y)] = blue
			}
		}

		for name, src := range map[string]image.Image{
			"rgba": rgba, "nrgba": nrgba, "gray": gray, "444": full, "422": wide,
		} {
			t.Run(fmt.Sprintf("%dx%d/%s", w, h, name), func(t *testing.T) {
				b, err := encodeToBytes(src, EncodeOptions{Lossless: true})
				if err != nil {
					t.Fatal(err)
				}

				img, err := Decode(bytes.NewReader(b), Options{ToYCbCr: true})
				if err != nil {
					t.Fatal(err)
				}

				got, ok := img.(*image.YCbCr)
				if !ok {
					t.Fatalf("image = %T", img)
				}

				if got.Rect != r {
					t.Fatalf("bounds = %v, want %v", got.Rect, r)
				}

				// Lossless coding of the converted planes has to give them
				// back, whatever the padding did around them.
				want := toYCbCr420(src, false)
				for y := range h {
					for x := range w {
						if got.Y[y*got.YStride+x] != want.Y[y*want.YStride+x] {
							t.Fatalf("luma at %d,%d = %d, want %d", x, y,
								got.Y[y*got.YStride+x], want.Y[y*want.YStride+x])
						}
					}
				}
			})
		}
	}
}

// samePlanes compares two images row by row, since a decoded picture is a
// window on the coded planes and carries their stride rather than its width.
func samePlanes(a, b *image.YCbCr) bool {
	if a.Rect != b.Rect {
		return false
	}

	w, h := a.Rect.Dx(), a.Rect.Dy()
	cw, ch := (w+1)/2, (h+1)/2

	for y := range h {
		if !bytes.Equal(a.Y[y*a.YStride:][:w], b.Y[y*b.YStride:][:w]) {
			return false
		}
	}

	for y := range ch {
		if !bytes.Equal(a.Cb[y*a.CStride:][:cw], b.Cb[y*b.CStride:][:cw]) ||
			!bytes.Equal(a.Cr[y*a.CStride:][:cw], b.Cr[y*b.CStride:][:cw]) {
			return false
		}
	}

	return true
}

func encodeToBytes(img image.Image, opts ...EncodeOptions) ([]byte, error) {
	var b bytes.Buffer
	err := Encode(&b, img, opts...)

	return b.Bytes(), err
}

// TestEncodeBitDepth writes above eight bits, where the samples leave
// image.YCbCr behind and the decoder configuration record has to say so, and
// keeps the alpha through it.
func TestEncodeBitDepth(t *testing.T) {
	const w, h = 64, 48

	src := image.NewNRGBA64(image.Rect(0, 0, w, h))

	for y := range h {
		for x := range w {
			src.SetNRGBA64(x, y, color.NRGBA64{
				R: uint16(x * 1000), G: uint16(y * 1300), B: 40000,
				A: uint16(min((x+y)*900, 65535)),
			})
		}
	}

	for _, depth := range []int{8, 10, 12} {
		for name, chroma := range map[string]ChromaFormat{
			"420": Chroma420, "444": Chroma444, "gray": ChromaGray,
		} {
			t.Run(fmt.Sprintf("d%d/%s", depth, name), func(t *testing.T) {
				data, err := encodeToBytes(src, EncodeOptions{BitDepth: depth,
					Chroma: chroma, Quality: 95})
				if err != nil {
					t.Fatal(err)
				}

				img, err := Decode(bytes.NewReader(data))
				if err != nil {
					t.Fatal(err)
				}

				if got := img.Bounds(); got != src.Rect {
					t.Fatalf("bounds = %v", got)
				}

				for y := range h {
					for x := range w {
						_, _, _, got := img.At(x, y).RGBA()
						_, _, _, want := src.At(x, y).RGBA()

						if d := int(got>>8) - int(want>>8); d > 3 || d < -3 {
							t.Fatalf("alpha at %d,%d = %d, want %d", x, y, got>>8, want>>8)
						}
					}
				}

				if _, err := exec.LookPath("heif-info"); err != nil {
					return
				}

				in := filepath.Join(t.TempDir(), "d.heic")
				if err := os.WriteFile(in, data, 0o644); err != nil {
					t.Fatal(err)
				}

				b, err := exec.Command("heif-info", in).CombinedOutput()
				if err != nil {
					t.Fatalf("heif-info: %v: %s", err, b)
				}

				for _, want := range []string{
					fmt.Sprintf("bit depth: %d", depth), "alpha channel: yes",
				} {
					if !strings.Contains(string(b), want) {
						t.Fatalf("heif-info has no %q:\n%s", want, b)
					}
				}
			})
		}
	}
}

// gridSource is a picture whose colour and alpha both vary in both directions,
// so a tile put in the wrong place shows up.
func gridSourceImage(w, h int) *image.NRGBA {
	src := image.NewNRGBA(image.Rect(0, 0, w, h))

	for y := range h {
		for x := range w {
			src.SetNRGBA(x, y, color.NRGBA{
				R: uint8(x), G: uint8(y), B: uint8(x ^ y),
				A: uint8(min((x+y)*255/(w+h-2), 255)),
			})
		}
	}

	return src
}

// TestEncodeGrid holds a tiled picture to the same picture coded as one item.
// The coding is lossless, so the two have to agree sample for sample however
// the tiles fall.
func TestEncodeGrid(t *testing.T) {
	for _, size := range [][2]int{{300, 200}, {129, 97}, {512, 512}, {1000, 700}} {
		w, h := size[0], size[1]
		src := gridSourceImage(w, h)

		plain, err := encodeToBytes(src, EncodeOptions{Lossless: true})
		if err != nil {
			t.Fatal(err)
		}

		want, err := Decode(bytes.NewReader(plain), Options{ToYCbCr: true})
		if err != nil {
			t.Fatal(err)
		}

		for _, tile := range []int{64, 128, 256} {
			t.Run(fmt.Sprintf("%dx%d/tile%d", w, h, tile), func(t *testing.T) {
				data, err := encodeToBytes(src, EncodeOptions{Tile: tile, Lossless: true})
				if err != nil {
					t.Fatal(err)
				}

				got, err := Decode(bytes.NewReader(data), Options{ToYCbCr: true})
				if err != nil {
					t.Fatal(err)
				}

				if got.Bounds() != src.Rect {
					t.Fatalf("bounds = %v, want %v", got.Bounds(), src.Rect)
				}

				a, b := &want.(*image.NYCbCrA).YCbCr, &got.(*image.NYCbCrA).YCbCr

				for y := range h {
					for x := range w {
						if b.Y[b.YOffset(x, y)] != a.Y[a.YOffset(x, y)] {
							t.Fatalf("luma at %d,%d = %d, want %d",
								x, y, b.Y[b.YOffset(x, y)], a.Y[a.YOffset(x, y)])
						}

						if b.Cb[b.COffset(x, y)] != a.Cb[a.COffset(x, y)] ||
							b.Cr[b.COffset(x, y)] != a.Cr[a.COffset(x, y)] {
							t.Fatalf("chroma at %d,%d", x, y)
						}
					}
				}

				// The alpha is tied to each tile rather than to the grid.
				rgb, err := Decode(bytes.NewReader(data))
				if err != nil {
					t.Fatal(err)
				}

				out := rgb.(*image.NRGBA)

				for y := range h {
					for x := range w {
						if got, want := out.Pix[out.PixOffset(x, y)+3],
							src.Pix[src.PixOffset(x, y)+3]; got != want {
							t.Fatalf("alpha at %d,%d = %d, want %d", x, y, got, want)
						}
					}
				}
			})
		}
	}
}

func TestEncodeGridLongSide(t *testing.T) {
	for _, tc := range []struct {
		w, h int
		want string
	}{
		{16384, 16, "hvc1"},
		{17000, 64, "grid"},
		{17, 16385, "grid"},
	} {
		t.Run(fmt.Sprintf("%dx%d", tc.w, tc.h), func(t *testing.T) {
			src := image.NewGray(image.Rect(0, 0, tc.w, tc.h))
			for i := range src.Pix {
				src.Pix[i] = byte(i)
			}
			data, err := encodeToBytes(src, EncodeOptions{Chroma: ChromaGray, Lossless: true})
			if err != nil {
				t.Fatal(err)
			}
			f, err := parse(memSource(data))
			if err != nil {
				t.Fatal(err)
			}
			it, err := f.primary()
			if err != nil {
				t.Fatal(err)
			}
			if it.typ != tc.want {
				t.Errorf("primary is %q, want %q", it.typ, tc.want)
			}
			img, err := Decode(bytes.NewReader(data), Options{ToYCbCr: true})
			if err != nil {
				t.Fatal(err)
			}
			if img.Bounds() != src.Bounds() {
				t.Fatalf("bounds = %v, want %v", img.Bounds(), src.Bounds())
			}
			for _, p := range []image.Point{{}, {X: tc.w - 1, Y: tc.h - 1}} {
				got := color.GrayModel.Convert(img.At(p.X, p.Y))
				if got != src.At(p.X, p.Y) {
					t.Errorf("at %v got %v, want %v", p, got, src.At(p.X, p.Y))
				}
			}
		})
	}
}

func TestMissingDecoderConfig(t *testing.T) {
	var f heicFile
	if err := f.add(encItem{typ: "hvc1"}, nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("missing parameter sets: got %v, want ErrInvalid", err)
	}
	if len(f.items) != 0 {
		t.Fatal("added an hvc1 item without a decoder configuration")
	}
}

// TestEncodeGridLarge codes a picture larger than any level admits, which
// A.4.1 caps at hevc.MaxLumaSamples and the format answers with a grid.
func TestEncodeGridLarge(t *testing.T) {
	const w, h = 6000, 6000

	if w*h <= hevc.MaxLumaSamples {
		t.Fatalf("%d samples is not over the cap", w*h)
	}

	if _, err := hevc.NewEncoder(hevc.EncoderOptions{Width: w, Height: h,
		Chroma: hevc.ChromaMono}); err == nil {
		t.Fatal("a picture no level admits was accepted")
	}

	src := image.NewGray(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			src.Pix[y*w+x] = uint8((x >> 4) ^ (y >> 4))
		}
	}

	data, err := encodeToBytes(src, EncodeOptions{Chroma: ChromaGray, Quality: 50})
	if err != nil {
		t.Fatal(err)
	}

	f, err := parse(memSource(data))
	if err != nil {
		t.Fatal(err)
	}

	it, err := f.primary()
	if err != nil {
		t.Fatal(err)
	}

	if it.typ != "grid" {
		t.Fatalf("primary is %q, want grid", it.typ)
	}

	// A picture this large is past DefaultFrameSizeLimit on a 32 bit build,
	// which is the point of the limit rather than something to work around.
	if DefaultFrameSizeLimit < w*h {
		return
	}

	img, err := Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}

	if got := img.Bounds(); got != src.Rect {
		t.Fatalf("bounds = %v, want %v", got, src.Rect)
	}
}

// TestEncodeExternalGrid holds a grid to libheif, which assembles it from the
// item references rather than from anything our own reader agrees with.
func TestEncodeExternalGrid(t *testing.T) {
	if _, err := exec.LookPath("heif-info"); err != nil {
		t.Skip("heif-info not installed")
	}

	data, err := encodeToBytes(gridSourceImage(300, 200),
		EncodeOptions{Tile: 64, Lossless: true})
	if err != nil {
		t.Fatal(err)
	}

	in := filepath.Join(t.TempDir(), "grid.heic")
	if err := os.WriteFile(in, data, 0o644); err != nil {
		t.Fatal(err)
	}

	b, err := exec.Command("heif-info", in).CombinedOutput()
	if err != nil {
		t.Fatalf("heif-info: %v: %s", err, b)
	}

	for _, want := range []string{
		"image: 300x200", "tiles: 5x4, tile size: 64x64", "alpha channel: yes",
	} {
		if !strings.Contains(string(b), want) {
			t.Fatalf("heif-info has no %q:\n%s", want, b)
		}
	}
}

// TestEncodeChroma writes each chroma sampling and reads the planes back. The
// coding is lossless, so a converted picture has to come back exactly.
func TestEncodeChroma(t *testing.T) {
	for name, chroma := range map[string]ChromaFormat{
		"420": Chroma420, "422": Chroma422, "444": Chroma444, "gray": ChromaGray,
	} {
		for _, size := range [][2]int{{64, 48}, {51, 35}, {32, 32}} {
			w, h := size[0], size[1]

			t.Run(fmt.Sprintf("%s/%dx%d", name, w, h), func(t *testing.T) {
				src := image.NewRGBA(image.Rect(0, 0, w, h))

				for y := range h {
					for x := range w {
						o := src.PixOffset(x, y)
						src.Pix[o] = byte(x * 5)
						src.Pix[o+1] = byte(y * 7)
						src.Pix[o+2] = byte(x + y)
						src.Pix[o+3] = 255
					}
				}

				data, err := encodeToBytes(src, EncodeOptions{Chroma: chroma, Lossless: true})
				if err != nil {
					t.Fatal(err)
				}

				img, err := Decode(bytes.NewReader(data), Options{ToYCbCr: true})
				if err != nil {
					t.Fatal(err)
				}

				if got := img.Bounds(); got != image.Rect(0, 0, w, h) {
					t.Fatalf("bounds = %v", got)
				}

				if chroma == ChromaGray {
					got, ok := img.(*image.Gray)
					if !ok {
						t.Fatalf("image = %T, want *image.Gray", img)
					}

					want := toGray(src, false)
					for y := range h {
						for x := range w {
							if got.Pix[got.PixOffset(x, y)] != want[y*w+x] {
								t.Fatalf("luma at %d,%d = %d, want %d", x, y,
									got.Pix[got.PixOffset(x, y)], want[y*w+x])
							}
						}
					}

					return
				}

				got, ok := img.(*image.YCbCr)
				if !ok {
					t.Fatalf("image = %T, want *image.YCbCr", img)
				}

				if got.SubsampleRatio != ratioOf(chroma) {
					t.Fatalf("ratio = %v, want %v", got.SubsampleRatio, ratioOf(chroma))
				}

				sw, sh := ratioSub(ratioOf(chroma))
				want := toYCbCr(src, ratioOf(chroma), false)

				for y := range h {
					for x := range w {
						if got.Y[got.YOffset(x, y)] != want.Y[want.YOffset(x, y)] {
							t.Fatalf("luma at %d,%d = %d, want %d", x, y,
								got.Y[got.YOffset(x, y)], want.Y[want.YOffset(x, y)])
						}
					}
				}

				for y := range h / sh {
					for x := range w / sw {
						g, o := got.COffset(x*sw, y*sh), want.COffset(x*sw, y*sh)
						if got.Cb[g] != want.Cb[o] || got.Cr[g] != want.Cr[o] {
							t.Fatalf("chroma at %d,%d = %d,%d, want %d,%d", x, y,
								got.Cb[g], got.Cr[g], want.Cb[o], want.Cr[o])
						}
					}
				}
			})
		}
	}
}

// TestEncodeExternalChroma holds the decoder configuration record to libheif,
// which reads the sampling out of it rather than out of the bitstream and gets
// a picture of the wrong shape when it does not say.
func TestEncodeExternalChroma(t *testing.T) {
	if _, err := exec.LookPath("heif-info"); err != nil {
		t.Skip("heif-info not installed")
	}

	src := image.NewRGBA(image.Rect(0, 0, 64, 48))
	for i := range src.Pix {
		src.Pix[i] = byte(i * 11)
	}

	for i := 3; i < len(src.Pix); i += 4 {
		src.Pix[i] = 255
	}

	for _, c := range []struct {
		chroma ChromaFormat
		want   string
	}{
		{Chroma420, "colorspace: YCbCr, 4:2:0"},
		{Chroma422, "colorspace: YCbCr, 4:2:2"},
		{Chroma444, "colorspace: YCbCr, 4:4:4"},
		{ChromaGray, "colorspace: monochrome"},
	} {
		t.Run(c.want, func(t *testing.T) {
			data, err := encodeToBytes(src, EncodeOptions{Chroma: c.chroma})
			if err != nil {
				t.Fatal(err)
			}

			in := filepath.Join(t.TempDir(), "c.heic")
			if err := os.WriteFile(in, data, 0o644); err != nil {
				t.Fatal(err)
			}

			b, err := exec.Command("heif-info", in).CombinedOutput()
			if err != nil {
				t.Fatalf("heif-info: %v: %s", err, b)
			}

			if !strings.Contains(string(b), c.want) {
				t.Fatalf("heif-info has no %q:\n%s", c.want, b)
			}

			if !strings.Contains(string(b), "bit depth: 8") {
				t.Fatalf("heif-info has no bit depth:\n%s", b)
			}
		})
	}
}

// alphaSource is a picture whose alpha runs the whole way from clear to opaque
// and whose color does not follow it, so compositing shows up.
func alphaSource(w, h int) *image.NRGBA {
	src := image.NewNRGBA(image.Rect(0, 0, w, h))

	for y := range h {
		for x := range w {
			o := src.PixOffset(x, y)
			src.Pix[o] = byte(x * 4)
			src.Pix[o+1] = byte(y * 5)
			src.Pix[o+2] = 200
			src.Pix[o+3] = byte(min((x+y)*255/(w+h-2), 255))
		}
	}

	return src
}

// TestEncodeAlpha writes the alpha of a picture as the auxiliary item of
// 23008-12 Annex F and reads it back, over the image types that carry one.
func TestEncodeAlpha(t *testing.T) {
	const w, h = 64, 48

	nrgba := alphaSource(w, h)

	// The same picture premultiplied, which has to come back un-premultiplied.
	rgba := image.NewRGBA(nrgba.Rect)
	draw.Draw(rgba, rgba.Rect, nrgba, image.Point{}, draw.Src)

	nycc := image.NewNYCbCrA(nrgba.Rect, image.YCbCrSubsampleRatio420)
	for y := range h {
		for x := range w {
			o := nrgba.PixOffset(x, y)
			yy, cb, cr := rgbToYCbCr(nrgba.Pix[o], nrgba.Pix[o+1], nrgba.Pix[o+2])
			nycc.Y[nycc.YOffset(x, y)] = yy
			nycc.Cb[nycc.COffset(x, y)] = cb
			nycc.Cr[nycc.COffset(x, y)] = cr
			nycc.A[nycc.AOffset(x, y)] = nrgba.Pix[o+3]
		}
	}

	for name, src := range map[string]image.Image{
		"nrgba": nrgba, "rgba": rgba, "nycbcra": nycc,
	} {
		t.Run(name, func(t *testing.T) {
			data, err := encodeToBytes(src, EncodeOptions{Lossless: true})
			if err != nil {
				t.Fatal(err)
			}

			img, err := Decode(bytes.NewReader(data))
			if err != nil {
				t.Fatal(err)
			}

			got, ok := img.(*image.NRGBA)
			if !ok {
				t.Fatalf("image = %T", img)
			}

			for y := range h {
				for x := range w {
					wa := nrgba.Pix[nrgba.PixOffset(x, y)+3]
					if ga := got.Pix[got.PixOffset(x, y)+3]; ga != wa {
						t.Fatalf("alpha at %d,%d = %d, want %d", x, y, ga, wa)
					}
				}
			}

			// The color has to survive where the alpha did not hide it, which
			// compositing over black would have taken away.
			o, go_ := nrgba.PixOffset(w-1, h-1), got.PixOffset(w-1, h-1)
			for c := range 3 {
				if d := int(got.Pix[go_+c]) - int(nrgba.Pix[o+c]); d > 3 || d < -3 {
					t.Fatalf("colour at the opaque corner = %v, want %v",
						got.Pix[go_:go_+3], nrgba.Pix[o:o+3])
				}
			}

			// ToYCbCr hands the alpha back as its own plane.
			img, err = Decode(bytes.NewReader(data), Options{ToYCbCr: true})
			if err != nil {
				t.Fatal(err)
			}

			if _, ok := img.(*image.NYCbCrA); !ok {
				t.Fatalf("ToYCbCr image = %T", img)
			}
		})
	}
}

// TestEncodeOpaqueNoAlpha keeps an opaque picture down to one item, whatever
// image type it arrives as.
func TestEncodeOpaqueNoAlpha(t *testing.T) {
	const w, h = 32, 32

	opaque := image.NewNRGBA(image.Rect(0, 0, w, h))
	for i := range opaque.Pix {
		opaque.Pix[i] = byte(i)
	}

	for i := 3; i < len(opaque.Pix); i += 4 {
		opaque.Pix[i] = 255
	}

	gray := image.NewGray(opaque.Rect)
	for i := range gray.Pix {
		gray.Pix[i] = byte(i * 7)
	}

	for name, src := range map[string]image.Image{"nrgba": opaque, "gray": gray} {
		t.Run(name, func(t *testing.T) {
			data, err := encodeToBytes(src)
			if err != nil {
				t.Fatal(err)
			}

			f, err := parse(memSource(data))
			if err != nil {
				t.Fatal(err)
			}

			if n := len(f.meta.items); n != 1 {
				t.Fatalf("items = %d, want 1", n)
			}

			img, err := Decode(bytes.NewReader(data))
			if err != nil {
				t.Fatal(err)
			}

			if _, ok := img.(*image.NRGBA); !ok {
				t.Fatalf("image = %T", img)
			}
		})
	}
}

// fakeICC is a syntactically well-formed ICC v4 profile header, which is as
// much as a container needs to carry one.
func fakeICC() []byte {
	icc := make([]byte, 132)
	binary.BigEndian.PutUint32(icc, uint32(len(icc)))
	copy(icc[4:], "none")
	binary.BigEndian.PutUint32(icc[8:], 0x04300000)
	copy(icc[12:], "mntr")
	copy(icc[16:], "RGB ")
	copy(icc[20:], "XYZ ")
	copy(icc[36:], "acsp")

	return icc
}

// TestEncodeICC writes a color profile beside the nclx description rather than
// instead of it, so a reader gets the matrix the samples are coded with and the
// profile the color means.
func TestEncodeICC(t *testing.T) {
	icc := fakeICC()

	src := image.NewRGBA(image.Rect(0, 0, 32, 32))
	for i := range src.Pix {
		src.Pix[i] = byte(i * 13)
	}

	for i := 3; i < len(src.Pix); i += 4 {
		src.Pix[i] = 255
	}

	data, err := encodeToBytes(src, EncodeOptions{ICC: icc})
	if err != nil {
		t.Fatal(err)
	}

	_, ci, err := DecodeColor(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(ci.ICCP, icc) {
		t.Fatalf("ICCP = %d bytes, want %d", len(ci.ICCP), len(icc))
	}

	// The nclx description has to survive next to it, or the samples cannot be
	// turned into color at all.
	if ci.Matrix != encMatrix || ci.Primaries != encPrimaries ||
		ci.Transfer != encTransfer || !ci.FullRange {
		t.Fatalf("colour = %+v", ci)
	}

	// An image with no profile carries no colr of that kind.
	plain, err := encodeToBytes(src)
	if err != nil {
		t.Fatal(err)
	}

	if _, ci, err = DecodeColor(bytes.NewReader(plain)); err != nil {
		t.Fatal(err)
	}

	if ci.ICCP != nil {
		t.Fatalf("unasked profile of %d bytes", len(ci.ICCP))
	}

	if _, err := exec.LookPath("heif-info"); err != nil {
		return
	}

	in := filepath.Join(t.TempDir(), "icc.heic")
	if err := os.WriteFile(in, data, 0o644); err != nil {
		t.Fatal(err)
	}

	b, err := exec.Command("heif-info", in).CombinedOutput()
	if err != nil {
		t.Fatalf("heif-info: %v: %s", err, b)
	}

	if !strings.Contains(string(b), "color profile: prof") {
		t.Fatalf("heif-info found no profile:\n%s", b)
	}
}

// TestEncodeMetadata writes Exif and XMP as items describing the picture, which
// is where DecodeExif and RawXMP look for them.
func TestEncodeMetadata(t *testing.T) {
	exif := []byte{
		'I', 'I', 42, 0, 8, 0, 0, 0,
		1, 0,
		0x12, 0x01, 3, 0, 1, 0, 0, 0, 6, 0, 0, 0,
		0, 0, 0, 0,
	}
	xmp := []byte(`<?xpacket begin=""?><x:xmpmeta xmlns:x="adobe:ns:meta/"/><?xpacket end="w"?>`)

	src := image.NewGray(image.Rect(0, 0, 32, 32))
	for i := range src.Pix {
		src.Pix[i] = byte(i * 3)
	}

	data, err := encodeToBytes(src, EncodeOptions{Exif: exif, XMP: xmp})
	if err != nil {
		t.Fatal(err)
	}

	got, err := RawExif(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("RawExif: %v", err)
	}

	if !bytes.Equal(got, exif) {
		t.Fatalf("exif = %x, want %x", got, exif)
	}

	// The payload has to be a readable Exif item, not only the same bytes back.
	ex, err := DecodeExif(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("DecodeExif: %v", err)
	}

	if ex.Orientation != 6 {
		t.Fatalf("orientation = %d, want 6", ex.Orientation)
	}

	if got, err := RawXMP(bytes.NewReader(data)); err != nil || !bytes.Equal(got, xmp) {
		t.Fatalf("RawXMP = %q, %v", got, err)
	}

	if _, err := Decode(bytes.NewReader(data)); err != nil {
		t.Fatalf("decode: %v", err)
	}
}

// TestEncodeExternalAlpha holds the auxiliary item to libheif, which is the
// reader that decides whether an alpha channel was written the way the format
// asks rather than the way our own reader happens to accept.
func TestEncodeExternalAlpha(t *testing.T) {
	if _, err := exec.LookPath("heif-dec"); err != nil {
		t.Skip("heif-dec not installed")
	}

	const w, h = 64, 48

	src := alphaSource(w, h)

	data, err := encodeToBytes(src, EncodeOptions{Lossless: true})
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()

	in := filepath.Join(dir, "alpha.heic")
	if err := os.WriteFile(in, data, 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := exec.LookPath("heif-info"); err == nil {
		b, err := exec.Command("heif-info", in).CombinedOutput()
		if err != nil {
			t.Fatalf("heif-info: %v: %s", err, b)
		}

		if !strings.Contains(string(b), "alpha channel: yes") {
			t.Fatalf("heif-info found no alpha:\n%s", b)
		}
	}

	out := filepath.Join(dir, "alpha.png")
	if b, err := exec.Command("heif-dec", in, out).CombinedOutput(); err != nil {
		t.Fatalf("heif-dec: %v: %s", err, b)
	}

	f, err := os.Open(out)
	if err != nil {
		t.Fatal(err)
	}

	defer f.Close()

	img, err := png.Decode(f)
	if err != nil {
		t.Fatal(err)
	}

	if got := img.Bounds(); got != src.Rect {
		t.Fatalf("bounds = %v, want %v", got, src.Rect)
	}

	for y := range h {
		for x := range w {
			_, _, _, a := img.At(x, y).RGBA()
			if got, want := uint8(a>>8), src.Pix[src.PixOffset(x, y)+3]; got != want {
				t.Fatalf("libheif alpha at %d,%d = %d, want %d", x, y, got, want)
			}
		}
	}
}

// TestEncodeExternalMetadata holds the Exif and XMP items to libheif, which
// finds them by the item reference back to the picture.
func TestEncodeExternalMetadata(t *testing.T) {
	if _, err := exec.LookPath("heif-info"); err != nil {
		t.Skip("heif-info not installed")
	}

	exif := append([]byte{'I', 'I', 42, 0, 8, 0, 0, 0, 0, 0}, make([]byte, 6)...)
	xmp := []byte("<x:xmpmeta xmlns:x=\"adobe:ns:meta/\"/>")

	src := image.NewGray(image.Rect(0, 0, 32, 32))
	for i := range src.Pix {
		src.Pix[i] = byte(i * 5)
	}

	data, err := encodeToBytes(src, EncodeOptions{Exif: exif, XMP: xmp})
	if err != nil {
		t.Fatal(err)
	}

	in := filepath.Join(t.TempDir(), "meta.heic")
	if err := os.WriteFile(in, data, 0o644); err != nil {
		t.Fatal(err)
	}

	b, err := exec.Command("heif-info", in).CombinedOutput()
	if err != nil {
		t.Fatalf("heif-info: %v: %s", err, b)
	}

	for _, want := range []string{
		fmt.Sprintf("Exif: %d bytes", len(exif)+4),
		fmt.Sprintf("XMP: %d bytes", len(xmp)),
		"application/rdf+xml",
	} {
		if !strings.Contains(string(b), want) {
			t.Fatalf("heif-info has no %q:\n%s", want, b)
		}
	}
}

// TestEncodeExternal holds the written container to libheif rather than to our
// own reader, which is lenient about things a file should not do: a zero extent
// length reads as the rest of the file here and as nothing there, and a file
// with no color description at all is anyone's guess.
func TestEncodeExternal(t *testing.T) {
	if _, err := exec.LookPath("heif-dec"); err != nil {
		t.Skip("heif-dec not installed")
	}

	for _, size := range [][2]int{{32, 32}, {176, 144}, {50, 34}, {51, 35}} {
		width, height := size[0], size[1]

		src := image.NewYCbCr(image.Rect(0, 0, width, height), image.YCbCrSubsampleRatio420)
		for i := range src.Y {
			src.Y[i] = byte(i*17 + i/13)
		}

		for i := range src.Cb {
			src.Cb[i] = byte(i*29 + 7)
			src.Cr[i] = byte(i*43 + 11)
		}

		data, err := encodeToBytes(src, EncodeOptions{Lossless: true})
		if err != nil {
			t.Fatal(err)
		}

		dir := t.TempDir()

		in := filepath.Join(dir, "encoded.heic")
		if err := os.WriteFile(in, data, 0o644); err != nil {
			t.Fatal(err)
		}

		out := filepath.Join(dir, "decoded.y4m")

		cmd := exec.Command("heif-dec", "--quiet", in, out)
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%dx%d: heif-dec: %v: %s", width, height, err, b)
		}

		gotW, gotH, planes, err := y4mFrame(out)
		if err != nil {
			t.Fatalf("%dx%d: %v", width, height, err)
		}

		if gotW != width || gotH != height {
			t.Fatalf("%dx%d: libheif decoded %dx%d", width, height, gotW, gotH)
		}

		// libheif hands back the picture the clean aperture leaves, which is
		// the one that went in.
		ycc := toYCbCr420(src, false)
		cw, ch := (width+1)/2, (height+1)/2

		var want []byte

		for y := range height {
			want = append(want, ycc.Y[y*ycc.YStride:][:width]...)
		}

		for y := range ch {
			want = append(want, ycc.Cb[y*ycc.CStride:][:cw]...)
		}

		for y := range ch {
			want = append(want, ycc.Cr[y*ycc.CStride:][:cw]...)
		}

		if !bytes.Equal(planes, want) {
			t.Fatalf("%dx%d: libheif decoded %d bytes, want %d equal", width, height, len(planes), len(want))
		}
	}
}

// y4mFrame returns the size and sample data of the one frame in a YUV4MPEG2
// file.
func y4mFrame(path string) (int, int, []byte, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, 0, nil, err
	}

	var w, h int

	for line := range 2 {
		i := bytes.IndexByte(b, '\n')
		if i < 0 {
			return 0, 0, nil, errors.New("truncated y4m")
		}

		if line == 0 {
			for _, f := range strings.Fields(string(b[:i])) {
				switch f[0] {
				case 'W':
					w, _ = strconv.Atoi(f[1:])
				case 'H':
					h, _ = strconv.Atoi(f[1:])
				}
			}
		}

		b = b[i+1:]
	}

	return w, h, b, nil
}

func BenchmarkEncode(b *testing.B) {
	const width, height = 176, 144

	src := image.NewYCbCr(image.Rect(0, 0, width, height), image.YCbCrSubsampleRatio420)
	for i := range src.Y {
		src.Y[i] = byte(i*17 + i/13)
	}
	for i := range src.Cb {
		src.Cb[i] = byte(i*29 + 7)
		src.Cr[i] = byte(i*43 + 11)
	}

	b.ReportAllocs()
	b.SetBytes(width * height * 3 / 2)
	b.ResetTimer()

	for b.Loop() {
		if _, err := encodeToBytes(src); err != nil {
			b.Fatal(err)
		}
	}
}

// referencePlanes holds the digest of each file's decoded planes, taken from
// libde265 decoding the same item data.
func referencePlanes(t *testing.T) map[string]string {
	t.Helper()

	b, err := os.ReadFile(filepath.Join("testdata", "planes.md5"))
	if err != nil {
		t.Fatal(err)
	}

	want := make(map[string]string)

	for line := range strings.Lines(string(b)) {
		f := strings.Fields(line)
		if len(f) == 2 {
			want[f[1]] = f[0]
		}
	}

	return want
}

// planarBytes serialises the decoded planes the way a raw YUV dump would, so
// the digest can be compared against a reference decoder's output.
func planarBytes(t *testing.T, name string) []byte {
	t.Helper()

	img, err := Decode(bytes.NewReader(mustRead(t, name)), Options{ToYCbCr: true})
	if err != nil {
		t.Fatalf("decode: %v", err)
	}

	var out []byte

	appendPlane := func(pix []uint8, stride, w, h int) {
		for y := range h {
			out = append(out, pix[y*stride:y*stride+w]...)
		}
	}

	switch m := img.(type) {
	case *image.Gray:
		appendPlane(m.Pix, m.Stride, m.Rect.Dx(), m.Rect.Dy())

	case *image.YCbCr:
		appendYCbCr(&out, m, appendPlane)

	case *image.NYCbCrA:
		appendYCbCr(&out, &m.YCbCr, appendPlane)

	default:
		t.Fatalf("ToYCbCr returned %T", img)
	}

	return out
}

func appendYCbCr(out *[]byte, m *image.YCbCr, add func([]uint8, int, int, int)) {
	w, h := m.Rect.Dx(), m.Rect.Dy()

	cw, ch := w, h

	switch m.SubsampleRatio {
	case image.YCbCrSubsampleRatio420:
		cw, ch = (w+1)/2, (h+1)/2
	case image.YCbCrSubsampleRatio422:
		cw = (w + 1) / 2
	}

	add(m.Y, m.YStride, w, h)
	add(m.Cb, m.CStride, cw, ch)
	add(m.Cr, m.CStride, cw, ch)
}

// TestDecodePlanes is the gate: the planes this package hands back must match
// what libde265 produces from the same item data.
func TestDecodePlanes(t *testing.T) {
	want := referencePlanes(t)

	for _, f := range testdataFiles(t) {
		name := filepath.Base(f)

		t.Run(name, func(t *testing.T) {
			sum, ok := want[name]
			if !ok {
				t.Fatalf("%s has no digest in testdata/planes.md5", name)
			}

			h := md5.Sum(planarBytes(t, f))
			if got := hex.EncodeToString(h[:]); got != sum {
				t.Errorf("planes digest %s, want %s", got, sum)
			}
		})
	}
}

func TestDecode(t *testing.T) {
	for _, f := range testdataFiles(t) {
		name := filepath.Base(f)

		t.Run(name, func(t *testing.T) {
			data := mustRead(t, f)

			cfg, err := DecodeConfig(bytes.NewReader(data))
			if err != nil {
				t.Fatalf("DecodeConfig: %v", err)
			}

			img, ci, err := DecodeColor(bytes.NewReader(data))
			if err != nil {
				t.Fatalf("DecodeColor: %v", err)
			}

			b := img.Bounds()
			if b.Dx() != cfg.Width || b.Dy() != cfg.Height {
				t.Errorf("decoded %dx%d, DecodeConfig said %dx%d",
					b.Dx(), b.Dy(), cfg.Width, cfg.Height)
			}

			switch img.(type) {
			case *image.NRGBA, *image.NRGBA64:
			default:
				t.Fatalf("Decode returned %T, want NRGBA or NRGBA64", img)
			}

			if img.ColorModel() != cfg.ColorModel {
				t.Errorf("color model %v, DecodeConfig said %v",
					img.ColorModel(), cfg.ColorModel)
			}

			if ci.Matrix == 0 && b.Empty() {
				t.Error("identity matrix with an empty image")
			}
		})
	}
}

// TestImageDecode checks the image.RegisterFormat registration.
func TestImageDecode(t *testing.T) {
	for _, f := range testdataFiles(t) {
		name := filepath.Base(f)

		t.Run(name, func(t *testing.T) {
			img, format, err := image.Decode(bytes.NewReader(mustRead(t, f)))
			if err != nil {
				t.Fatalf("image.Decode: %v", err)
			}

			if format != "heic" {
				t.Errorf("format %q, want heic", format)
			}

			if img.Bounds().Empty() {
				t.Error("empty image")
			}
		})
	}
}

func TestAlpha(t *testing.T) {
	img, err := Decode(bytes.NewReader(mustRead(t, "testdata/alpha.heic")))
	if err != nil {
		t.Fatal(err)
	}

	m, ok := img.(*image.NRGBA)
	if !ok {
		t.Fatalf("got %T", img)
	}

	// The fixture ramps alpha with x and is lossy coded, so the test is that
	// the ramp survives, not that any one sample is exact.
	left, right := int(m.Pix[3]), int(m.Pix[(m.Rect.Dx()-1)*4+3])

	if left > 8 {
		t.Errorf("alpha at the left edge = %d, want near 0", left)
	}

	if right < 240 {
		t.Errorf("alpha at the right edge = %d, want near opaque", right)
	}

	// An alpha channel that decoded as a constant would pass the ends but is
	// not a ramp.
	mid := int(m.Pix[(m.Rect.Dx()/2)*4+3])
	if mid <= left || mid >= right {
		t.Errorf("alpha midpoint %d is not between %d and %d", mid, left, right)
	}
}

func TestToYCbCrTypes(t *testing.T) {
	cases := map[string]string{
		"basic.heic":     "*image.YCbCr",
		"chroma422.heic": "*image.YCbCr",
		"chroma444.heic": "*image.YCbCr",
		"alpha.heic":     "*image.NYCbCrA",
	}

	for name, want := range cases {
		t.Run(name, func(t *testing.T) {
			img, err := Decode(bytes.NewReader(mustRead(t, "testdata/"+name)),
				Options{ToYCbCr: true})
			if err != nil {
				t.Fatal(err)
			}

			if got := typeName(img); got != want {
				t.Errorf("got %s, want %s", got, want)
			}
		})
	}
}

func typeName(v any) string {
	switch v.(type) {
	case *image.YCbCr:
		return "*image.YCbCr"
	case *image.NYCbCrA:
		return "*image.NYCbCrA"
	case *image.Gray:
		return "*image.Gray"
	case *image.NRGBA:
		return "*image.NRGBA"
	case *image.NRGBA64:
		return "*image.NRGBA64"
	}

	return "unknown"
}

func TestSubsampleRatio(t *testing.T) {
	cases := map[string]image.YCbCrSubsampleRatio{
		"basic.heic":     image.YCbCrSubsampleRatio420,
		"chroma422.heic": image.YCbCrSubsampleRatio422,
		"chroma444.heic": image.YCbCrSubsampleRatio444,
	}

	for name, want := range cases {
		t.Run(name, func(t *testing.T) {
			img, err := Decode(bytes.NewReader(mustRead(t, "testdata/"+name)),
				Options{ToYCbCr: true})
			if err != nil {
				t.Fatal(err)
			}

			m, ok := img.(*image.YCbCr)
			if !ok {
				t.Fatalf("got %T", img)
			}

			if m.SubsampleRatio != want {
				t.Errorf("ratio %v, want %v", m.SubsampleRatio, want)
			}
		})
	}
}

func TestFrameSizeLimit(t *testing.T) {
	data := mustRead(t, "testdata/basic.heic")

	if _, err := Decode(bytes.NewReader(data), Options{FrameSizeLimit: 16}); err == nil {
		t.Error("a 320x240 image decoded under a 16 pixel limit")
	}

	if _, err := Decode(bytes.NewReader(data), Options{FrameSizeLimit: -1}); err != nil {
		t.Errorf("negative limit should remove it: %v", err)
	}

	lying := append([]byte(nil), data...)
	if got := binary.BigEndian.Uint32(lying[323:]); got != 320 {
		t.Fatalf("ispe width at 323 is %d, want 320", got)
	}
	binary.BigEndian.PutUint32(lying[323:], 1)
	binary.BigEndian.PutUint32(lying[327:], 1)

	if _, err := Decode(bytes.NewReader(lying), Options{FrameSizeLimit: 16}); !errors.Is(err, ErrUnsupported) {
		t.Errorf("ispe of 1x1 over a 320x240 picture under a 16 pixel limit: %v", err)
	}
}

func TestSampleTableBounds(t *testing.T) {
	stbl := func(table []byte) []byte {
		return append(box("ftyp", []byte("heic\x00\x00\x00\x00mif1heic")),
			box("moov", box("trak", box("mdia", box("minf", box("stbl", table)))))...)
	}

	cases := map[string][]byte{
		"stts": stbl(fullBox("stts", 0, 0, append(u32(1), append(u32(1<<24), u32(1)...)...))),
		"stsz": stbl(fullBox("stsz", 0, 0, append(u32(1), u32(1<<24)...))),
		"stco": stbl(fullBox("stco", 0, 0, append(u32(1<<24), u32(0)...))),
		"co64": stbl(fullBox("co64", 0, 0, u32(1<<24))),
	}

	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)

			_, err := DecodeConfig(bytes.NewReader(data))

			runtime.ReadMemStats(&after)

			if !errors.Is(err, ErrInvalid) {
				t.Fatalf("err = %v, want ErrInvalid", err)
			}

			if n := after.TotalAlloc - before.TotalAlloc; n > 1<<20 {
				t.Fatalf("%d bytes allocated for a %d byte file", n, len(data))
			}
		})
	}

	tr := &track{uniform: 1, count: 1 << 24, offsets: []uint64{0}, runs: []chunkRun{{1, 1 << 24}}}
	if err := tr.layout(100); !errors.Is(err, ErrInvalid) {
		t.Fatalf("layout of more samples than bytes: %v", err)
	}

	tr = &track{uniform: 3, count: 4, offsets: []uint64{0}, runs: []chunkRun{{1, 4}}}
	if err := tr.layout(12); err != nil || len(tr.samples) != 4 || tr.samples[3].off != 9 {
		t.Fatalf("layout = %v, %+v", err, tr.samples)
	}
}

// sequenceFile writes an image sequence of n copies of one coded picture.
func sequenceFile(t *testing.T, w, h, n int) []byte {
	t.Helper()

	src := image.NewYCbCr(image.Rect(0, 0, w, h), image.YCbCrSubsampleRatio420)
	for i := range src.Y {
		src.Y[i] = byte(i * 3)
	}

	enc, err := hevc.NewEncoder(hevc.EncoderOptions{Width: w, Height: h, QP: 30})
	if err != nil {
		t.Fatal(err)
	}

	nals, err := enc.Encode(hevc.Frame{Y: src.Y, Cb: src.Cb, Cr: src.Cr,
		StrideY: src.YStride, StrideC: src.CStride})
	if err != nil || len(nals) != 4 {
		t.Fatalf("encode: %v, %d NAL units", err, len(nals))
	}

	config, err := marshalHvcC(nals[:3])
	if err != nil {
		t.Fatal(err)
	}

	slice := hevc.MarshalNAL(nals[3])
	sample := append(u32(uint32(len(slice))), slice...)

	entry := make([]byte, 78)
	entry[7] = 1
	copy(entry[24:], append(u16(uint16(w)), u16(uint16(h))...))
	entry[33] = 1
	entry[74], entry[75], entry[76], entry[77] = 0, 24, 0xff, 0xff
	entry = append(entry, box("hvcC", config)...)

	stbl := func(off uint32) []byte {
		return box("stbl", concat(
			fullBox("stsd", 0, 0, append(u32(1), box("hvc1", entry)...)),
			fullBox("stts", 0, 0, concat(u32(1), u32(uint32(n)), u32(1))),
			fullBox("stsc", 0, 0, concat(u32(1), u32(1), u32(uint32(n)), u32(1))),
			fullBox("stsz", 0, 0, append(u32(uint32(len(sample))), u32(uint32(n))...)),
			fullBox("stco", 0, 0, concat(u32(1), u32(off)))))
	}

	mdat := bytes.Repeat(sample, n)

	file := func(off uint32) []byte {
		trak := box("trak", concat(
			fullBox("tkhd", 0, 0, concat(make([]byte, 8), u32(1), u32(0), u32(uint32(n)))),
			box("mdia", concat(
				fullBox("mdhd", 0, 0, concat(make([]byte, 8), u32(30), u32(uint32(n)))),
				fullBox("hdlr", 0, 0, append(u32(0), []byte("pict")...)),
				box("minf", stbl(off))))))

		return concat(box("ftyp", []byte("msf1\x00\x00\x00\x00msf1hevc")),
			box("moov", trak), box("mdat", mdat))
	}

	head := file(0)

	return file(uint32(len(head) - len(mdat)))
}

func concat(parts ...[]byte) []byte {
	var out []byte
	for _, p := range parts {
		out = append(out, p...)
	}

	return out
}

func TestSequenceBounds(t *testing.T) {
	const w, h, n = 64, 48, 1100

	data := sequenceFile(t, w, h, n)

	cfg, err := DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width != w || cfg.Height != h {
		t.Fatalf("config = %v, %v", cfg, err)
	}

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)

	img, err := Decode(bytes.NewReader(data))

	runtime.ReadMemStats(&after)

	if err != nil || img.Bounds().Dx() != w || img.Bounds().Dy() != h {
		t.Fatalf("Decode = %v, %v", img, err)
	}

	if got := after.TotalAlloc - before.TotalAlloc; got > 1<<20 {
		t.Fatalf("Decode of the first frame allocated %d bytes", got)
	}

	if _, err := DecodeAll(bytes.NewReader(data)); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("DecodeAll of %d frames under the default bound: %v", n, err)
	}

	if _, err := DecodeAll(bytes.NewReader(data), Options{MaxFrames: 100}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("DecodeAll of %d frames under a bound of 100: %v", n, err)
	}

	out, err := DecodeAll(bytes.NewReader(data), Options{MaxFrames: -1})
	if err != nil || len(out.Image) != n || len(out.Delay) != n {
		t.Fatalf("DecodeAll without a bound: %v, %d frames", err, len(out.Image))
	}

	out, err = DecodeAll(bytes.NewReader(sequenceFile(t, w, h, 7)))
	if err != nil || len(out.Image) != 7 || out.Delay[0] != 1.0/30 {
		t.Fatalf("DecodeAll of 7 frames: %v, %d frames, delay %v", err, len(out.Image), out.Delay)
	}
}

func TestGenericBrandForward(t *testing.T) {
	called := 0

	image.RegisterFormat("avif-test", "????ftypavif",
		func(r io.Reader) (image.Image, error) {
			called++

			return image.NewNRGBA(image.Rect(0, 0, 2, 2)), nil
		},
		func(r io.Reader) (image.Config, error) {
			called++

			return image.Config{Width: 2, Height: 2}, nil
		})

	avif := append(box("ftyp", []byte("mif1\x00\x00\x00\x00mif1avifmiaf")), box("meta", nil)...)

	img, name, err := image.Decode(bytes.NewReader(avif))
	if err != nil || name != "heic" || img.Bounds().Dx() != 2 || called != 1 {
		t.Fatalf("image.Decode = %v, %q, %v, called %d", img, name, err, called)
	}

	cfg, _, err := image.DecodeConfig(bytes.NewReader(avif))
	if err != nil || cfg.Width != 2 || called != 2 {
		t.Fatalf("image.DecodeConfig = %v, %v, called %d", cfg, err, called)
	}

	if _, err := Decode(bytes.NewReader(avif)); err == nil || called != 2 {
		t.Fatalf("Decode forwarded: %v, called %d", err, called)
	}

	heic := append(box("ftyp", []byte("mif1\x00\x00\x00\x00avifheic")), box("meta", nil)...)

	if _, _, err := image.Decode(bytes.NewReader(heic)); !errors.Is(err, ErrInvalid) || called != 2 {
		t.Fatalf("image.Decode of a HEVC brand = %v, called %d", err, called)
	}

	avis := append(box("ftyp", []byte("msf1\x00\x00\x00\x00avis")), box("moov", nil)...)

	if _, _, err := image.Decode(bytes.NewReader(avis)); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("image.Decode with no decoder for the brand = %v", err)
	}

	if _, _, err := image.DecodeConfig(bytes.NewReader(avis)); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("image.DecodeConfig with no decoder for the brand = %v", err)
	}

	for _, f := range testdataFiles(t) {
		if _, name, err := image.Decode(bytes.NewReader(mustRead(t, f))); err != nil || name != "heic" {
			t.Fatalf("%s: %q, %v", f, name, err)
		}
	}
}

func TestDecodeThumbnail(t *testing.T) {
	data := mustRead(t, "testdata/thumb.heic")

	cfg, err := DecodeThumbnailConfig(bytes.NewReader(data))
	if err != nil || cfg.Width != 64 || cfg.Height != 48 || cfg.ColorModel != color.NRGBAModel {
		t.Fatalf("config = %v, %v", cfg, err)
	}

	img, err := DecodeThumbnail(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}

	thumb, ok := img.(*image.NRGBA)
	if !ok || thumb.Rect != image.Rect(0, 0, 64, 48) {
		t.Fatalf("thumbnail = %T %v", img, img.Bounds())
	}

	planar, err := DecodeThumbnail(bytes.NewReader(data), Options{ToYCbCr: true})
	if err != nil {
		t.Fatal(err)
	}

	if ycc, ok := planar.(*image.YCbCr); !ok || ycc.Rect != thumb.Rect {
		t.Fatalf("planar thumbnail = %T %v", planar, planar.Bounds())
	}

	full, err := Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}

	mean := func(m *image.NRGBA) [3]float64 {
		var sum [3]float64
		for i := 0; i+3 < len(m.Pix); i += 4 {
			for c := range sum {
				sum[c] += float64(m.Pix[i+c])
			}
		}
		n := float64(len(m.Pix) / 4)

		return [3]float64{sum[0] / n, sum[1] / n, sum[2] / n}
	}

	a, b := mean(thumb), mean(full.(*image.NRGBA))
	for c := range a {
		if d := a[c] - b[c]; d > 8 || d < -8 {
			t.Fatalf("thumbnail mean %v, image mean %v", a, b)
		}
	}

	for _, name := range []string{"basic.heic", "alpha.heic"} {
		b := mustRead(t, "testdata/"+name)

		if _, err := DecodeThumbnail(bytes.NewReader(b)); !errors.Is(err, ErrNoThumbnail) {
			t.Errorf("%s: DecodeThumbnail: %v", name, err)
		}

		if _, err := DecodeThumbnailConfig(bytes.NewReader(b)); !errors.Is(err, ErrNoThumbnail) {
			t.Errorf("%s: DecodeThumbnailConfig: %v", name, err)
		}
	}

	if _, err := exec.LookPath("dec265"); err != nil {
		t.Skip("dec265 not installed")
	}

	f, err := parse(memSource(data))
	if err != nil {
		t.Fatal(err)
	}

	it, err := f.thumbnail()
	if err != nil {
		t.Fatal(err)
	}

	rec := f.meta.prop(it, "hvcC").hvcC

	var nals []hevc.NALUnit
	for _, b := range rec.NALUnits {
		u, ok := hevc.ParseNAL(b)
		if !ok {
			t.Fatal("bad parameter set")
		}
		nals = append(nals, u)
	}

	item, err := f.meta.data(it, f.src)
	if err != nil {
		t.Fatal(err)
	}
	nals = append(nals, hevc.SplitHVCC(item, rec.LengthSize)...)

	dir := t.TempDir()
	in := filepath.Join(dir, "thumb.h265")
	out := filepath.Join(dir, "thumb.yuv")

	if err := os.WriteFile(in, hevc.MarshalAnnexB(nals), 0o644); err != nil {
		t.Fatal(err)
	}

	if b, err := exec.Command("dec265", "-q", "-o", out, in).CombinedOutput(); err != nil {
		t.Fatalf("dec265: %v: %s", err, b)
	}

	yuv, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}

	// The item is coded 64x64 and the clean aperture keeps the top 64x48.
	ycc := planar.(*image.YCbCr)
	if len(yuv) != 64*64*3/2 {
		t.Fatalf("dec265 wrote %d bytes", len(yuv))
	}

	for y := range 48 {
		if !bytes.Equal(yuv[y*64:][:64], ycc.Y[y*ycc.YStride:][:64]) {
			t.Fatalf("luma row %d differs from dec265", y)
		}
	}

	for y := range 24 {
		if !bytes.Equal(yuv[64*64+y*32:][:32], ycc.Cb[y*ycc.CStride:][:32]) ||
			!bytes.Equal(yuv[64*64+32*32+y*32:][:32], ycc.Cr[y*ycc.CStride:][:32]) {
			t.Fatalf("chroma row %d differs from dec265", y)
		}
	}
}

func TestMetadataWithoutMeta(t *testing.T) {
	data := append(box("ftyp", []byte("heic\x00\x00\x00\x00mif1heic")), box("moov", nil)...)

	if _, err := DecodeExif(bytes.NewReader(data)); !errors.Is(err, ErrNoExif) {
		t.Errorf("DecodeExif: %v, want ErrNoExif", err)
	}

	if _, err := RawExif(bytes.NewReader(data)); !errors.Is(err, ErrNoExif) {
		t.Errorf("RawExif: %v, want ErrNoExif", err)
	}

	if _, err := RawXMP(bytes.NewReader(data)); !errors.Is(err, ErrNoXMP) {
		t.Errorf("RawXMP: %v, want ErrNoXMP", err)
	}
}

func TestInvalid(t *testing.T) {
	cases := map[string][]byte{
		"empty":     {},
		"truncated": mustRead(t, "testdata/basic.heic")[:64],
		"not heif":  []byte("this is not a container at all, not even close"),
	}

	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Decode(bytes.NewReader(data)); err == nil {
				t.Error("decoded successfully")
			}
		})
	}
}

// TestErrorPrefix pins the package name every error names itself with. The Exif
// reader was ported from Projects/gav1d and said "avif" for a long time.
func TestErrorPrefix(t *testing.T) {
	errs := []error{ErrInvalid, ErrUnsupported, ErrNoExif, ErrNoXMP}

	for _, data := range [][]byte{
		{},
		{'X', 'X', 0, 42, 0, 0, 0, 8},
		{'I', 'I', 43, 0, 8, 0, 0, 0},
		{'I', 'I', 42, 0, 1, 0, 0, 0},
	} {
		var exif Exif

		err := parseExifData(data, &exif)
		if err == nil {
			t.Fatalf("%x: no error", data)
		}

		errs = append(errs, err)
	}

	for _, err := range errs {
		if !strings.HasPrefix(err.Error(), "heic: ") {
			t.Errorf("error %q does not name the package", err)
		}
	}
}

func FuzzDecode(f *testing.F) {
	for _, name := range []string{"basic.heic", "alpha.heic", "chroma444.heic"} {
		b, err := os.ReadFile(filepath.Join("testdata", name))
		if err == nil {
			f.Add(b)
		}
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		// One goroutine, so a failure reproduces, and a small picture limit so
		// a mutated ispe cannot ask for one that takes seconds to fill.
		img, err := Decode(bytes.NewReader(data), Options{FrameSizeLimit: 1 << 16, Threads: 1})
		if err != nil {
			if !errors.Is(err, ErrInvalid) && !errors.Is(err, ErrUnsupported) {
				t.Fatalf("unexpected error type: %v", err)
			}

			return
		}

		if img.Bounds().Empty() {
			t.Fatal("decoded an empty image without error")
		}
	})
}

func TestDecodeAll(t *testing.T) {
	for _, f := range testdataFiles(t) {
		name := filepath.Base(f)

		t.Run(name, func(t *testing.T) {
			out, err := DecodeAll(bytes.NewReader(mustRead(t, f)))
			if err != nil {
				t.Fatal(err)
			}

			if len(out.Image) != 1 {
				t.Fatalf("a still gave %d frames", len(out.Image))
			}

			if len(out.Delay) != len(out.Image) {
				t.Errorf("%d delays for %d frames", len(out.Delay), len(out.Image))
			}
		})
	}
}

// TestRGBMatchesScalar checks the row kernels against the table-driven scalar
// path they replace, over every fixture, so an assembly or upsampling error
// cannot hide behind the planes-only digests.
func TestRGBMatchesScalar(t *testing.T) {
	for _, f := range testdataFiles(t) {
		name := filepath.Base(f)

		t.Run(name, func(t *testing.T) {
			data := mustRead(t, f)

			img, err := Decode(bytes.NewReader(data))
			if err != nil {
				t.Fatal(err)
			}

			want, err := decodeScalarRGB(data)
			if err != nil {
				t.Fatal(err)
			}

			var got, ref []uint8

			switch m := img.(type) {
			case *image.NRGBA:
				got, ref = m.Pix, want.(*image.NRGBA).Pix
			case *image.NRGBA64:
				got, ref = m.Pix, want.(*image.NRGBA64).Pix
			default:
				t.Fatalf("got %T", img)
			}

			if len(got) != len(ref) {
				t.Fatalf("%d bytes, want %d", len(got), len(ref))
			}

			worst, count := 0, 0

			for i := range got {
				if d := int(got[i]) - int(ref[i]); d != 0 {
					count++

					if d < 0 {
						d = -d
					}

					if d > worst {
						worst = d
					}
				}
			}

			// The kernels and rgbRow evaluate the same arithmetic in a
			// different order, so a target that contracts a multiply and an
			// add into one rounding step can land a unit away.
			if worst > 1 {
				t.Errorf("%d of %d bytes differ, worst by %d", count, len(got), worst)
			}

			if count != 0 {
				t.Logf("%d of %d bytes differ by one", count, len(got))
			}
		})
	}
}

// decodeScalarRGB converts with rgbRow rather than the row kernels.
func decodeScalarRGB(data []byte) (image.Image, error) {
	f, err := parse(memSource(data))
	if err != nil {
		return nil, err
	}

	forceScalarRow = true
	defer func() { forceScalarRow = false }()

	img, _, err := f.decodeStill(Options{})

	return img, err
}

// countReader reports how much of a stream something actually consumed.
type countReader struct {
	r io.Reader
	n int64
}

func (c *countReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)

	return n, err
}

// TestDecodeConfigReadsHeaderOnly holds DecodeConfig to the boxes it needs.
// Everything it reports comes from ftyp, meta and moov, which sit ahead of the
// media data, so reaching the media data at all is the bug this catches.
func TestDecodeConfigReadsHeaderOnly(t *testing.T) {
	for _, f := range testdataFiles(t) {
		name := filepath.Base(f)

		t.Run(name, func(t *testing.T) {
			data := mustRead(t, f)

			c := &countReader{r: bytes.NewReader(data)}

			cfg, err := DecodeConfig(c)
			if err != nil {
				t.Fatalf("DecodeConfig: %v", err)
			}

			want, err := DecodeConfig(bytes.NewReader(data))
			if err != nil {
				t.Fatal(err)
			}

			if cfg != want {
				t.Fatalf("config %+v, want %+v", cfg, want)
			}

			if c.n > int64(len(data))/2 {
				t.Errorf("read %d of %d bytes", c.n, len(data))
			}

			t.Logf("read %d of %d bytes (%.1f%%)", c.n, len(data),
				100*float64(c.n)/float64(len(data)))
		})
	}
}

// TestDecodeConfigStream checks a reader that is neither seekable nor readable
// at an offset, which is what image.DecodeConfig hands the decoder.
func TestDecodeConfigStream(t *testing.T) {
	for _, f := range testdataFiles(t) {
		name := filepath.Base(f)

		t.Run(name, func(t *testing.T) {
			data := mustRead(t, f)

			want, err := DecodeConfig(bytes.NewReader(data))
			if err != nil {
				t.Fatal(err)
			}

			got, format, err := image.DecodeConfig(iotest.OneByteReader(bytes.NewReader(data)))
			if err != nil {
				t.Fatalf("image.DecodeConfig: %v", err)
			}

			if format != "heic" {
				t.Errorf("format %q, want heic", format)
			}

			if got != want {
				t.Errorf("config %+v, want %+v", got, want)
			}
		})
	}
}

func pixOf(t *testing.T, img image.Image) []byte {
	t.Helper()

	switch m := img.(type) {
	case *image.NRGBA:
		return m.Pix
	case *image.NRGBA64:
		return m.Pix
	}

	t.Fatalf("decoded %T, want NRGBA or NRGBA64", img)

	return nil
}

// TestSourcePaths decodes through both forms of source, since srcFor picks
// between reading ranges and buffering on what the reader implements.
func TestSourcePaths(t *testing.T) {
	for _, f := range testdataFiles(t) {
		name := filepath.Base(f)

		t.Run(name, func(t *testing.T) {
			data := mustRead(t, f)

			// A bytes.Reader is a ReaderAt and a Seeker, so this reads ranges.
			ranged, err := Decode(bytes.NewReader(data))
			if err != nil {
				t.Fatalf("ranged: %v", err)
			}

			// A OneByteReader is neither, so this buffers the whole file.
			buffered, err := Decode(iotest.OneByteReader(bytes.NewReader(data)))
			if err != nil {
				t.Fatalf("buffered: %v", err)
			}

			if !bytes.Equal(pixOf(t, ranged), pixOf(t, buffered)) {
				t.Error("ranged and buffered decodes differ")
			}

			// A bytes.Buffer is read where it is, and to its end.
			b := bytes.NewBuffer(bytes.Clone(data))

			inPlace, err := Decode(b)
			if err != nil {
				t.Fatalf("in place: %v", err)
			}

			if !bytes.Equal(pixOf(t, ranged), pixOf(t, inPlace)) || b.Len() != 0 {
				t.Errorf("ranged and in place decodes differ, %d bytes left", b.Len())
			}

			src, err := srcFor(bytes.NewBuffer(data))
			if err != nil {
				t.Fatal(err)
			}

			if &src.b[0] != &data[0] {
				t.Error("a bytes.Buffer is copied")
			}
		})
	}
}

// TestDecodeFile decodes from an os.File, which is the reader the ranged path
// exists for.
func TestDecodeFile(t *testing.T) {
	for _, name := range testdataFiles(t) {
		t.Run(filepath.Base(name), func(t *testing.T) {
			want, err := Decode(bytes.NewReader(mustRead(t, name)))
			if err != nil {
				t.Fatal(err)
			}

			fh, err := os.Open(name)
			if err != nil {
				t.Fatal(err)
			}

			defer fh.Close()

			got, err := Decode(fh)
			if err != nil {
				t.Fatalf("from file: %v", err)
			}

			if !bytes.Equal(pixOf(t, got), pixOf(t, want)) {
				t.Error("decode from a file differs")
			}
		})
	}
}

// TestSourceConcurrent reads overlapping ranges at once, which is what a grid
// does with one goroutine per tile.
func TestSourceConcurrent(t *testing.T) {
	data := make([]byte, 64<<10)
	for i := range data {
		data[i] = byte(i * 7)
	}

	src := &source{r: bytes.NewReader(data), size: uint64(len(data))}

	var wg sync.WaitGroup

	for i := range 16 {
		wg.Add(1)

		go func() {
			defer wg.Done()

			off := uint64(i * 512)

			for range 32 {
				b, err := src.at(off, 4096)
				if err != nil {
					t.Error(err)

					return
				}

				if !bytes.Equal(b, data[off:off+4096]) {
					t.Errorf("range at %d differs", off)

					return
				}
			}
		}()
	}

	wg.Wait()
}

// heicCorpusBaseline is how many files of each set decode today. Raise one
// whenever the tally improves, so a regression fails rather than passing
// quietly.
var heicCorpusBaseline = map[string]int{
	"valid/nokia-conformance": 55,
	"valid/dsoprea-exif":      4,
	"valid/libheif-testdata":  1,
}

// TestConformanceCorpus decodes a corpus of HEIF files that lives outside the
// repository. CONFORMANCE_DIR is a colon separated list of corpora; every one
// of them is searched, and the ones holding no HEIF contribute nothing.
//
// It holds two rules beyond the tally. Nothing may panic, whatever the file,
// and nothing under valid/ may be reported as malformed: a file this package
// cannot render is ErrUnsupported, which is what tells a caller to reach for
// another decoder rather than to distrust the file.
func TestConformanceCorpus(t *testing.T) {
	env := os.Getenv("CONFORMANCE_DIR")
	if env == "" {
		t.Skip("set CONFORMANCE_DIR")
	}

	type entry struct{ root, path string }

	var files []entry

	for _, root := range strings.Split(env, ":") {
		filepath.Walk(root, func(p string, fi os.FileInfo, err error) error {
			if err != nil || fi.IsDir() {
				return nil
			}

			switch strings.ToLower(filepath.Ext(p)) {
			case ".heic", ".heif", ".hif", ".avif":
				files = append(files, entry{root, p})
			}

			return nil
		})
	}

	if len(files) == 0 {
		t.Skip("no HEIF corpus in CONFORMANCE_DIR")
	}

	sort.Slice(files, func(i, j int) bool { return files[i].path < files[j].path })

	ok := map[string]int{}
	unsupported := map[string]int{}
	sets := map[string]bool{}

	for _, f := range files {
		p := f.path

		rel, err := filepath.Rel(f.root, p)
		if err != nil {
			t.Fatal(err)
		}

		set := filepath.ToSlash(filepath.Dir(rel))
		sets[set] = true

		t.Run(filepath.ToSlash(rel), func(t *testing.T) {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("panic: %v", r)
				}
			}()

			fh, err := os.Open(p)
			if err != nil {
				t.Fatal(err)
			}

			defer fh.Close()

			_, err = Decode(fh)

			switch {
			case err == nil:
				ok[set]++
			case errors.Is(err, ErrUnsupported):
				unsupported[set]++
			case strings.HasPrefix(set, "valid/"):
				t.Errorf("a valid file failed as %v", err)
			}
		})
	}

	// A baseline holds only for a corpus that is actually present, so pointing
	// CONFORMANCE_DIR at some other collection reports rather than fails.
	for set, want := range heicCorpusBaseline {
		if sets[set] && ok[set] < want {
			t.Errorf("%s: %d decoded, baseline is %d", set, ok[set], want)
		}
	}

	names := make([]string, 0, len(sets))
	for set := range sets {
		names = append(names, set)
	}

	sort.Strings(names)

	for _, set := range names {
		t.Logf("%-28s decoded=%-4d unsupported=%d", set, ok[set], unsupported[set])
	}
}

// TestGridColor checks that a grid keeps its tiles' color description. Files
// whose only colr box is an ICC profile, as iPhones write, depend on it: their
// full-range BT.601 tiles were otherwise converted as limited-range GBR.
func TestGridColor(t *testing.T) {
	for _, cf := range []int{1, 3} {
		tile := &hevc.Picture{
			Width: 64, Height: 64, ChromaFormat: cf, BitDepth: 8,
			ColorPrimaries: 12, ColorTransfer: 1, ColorMatrix: 6, FullRange: true,
		}

		g := newGrid(tile, gridInfo{rows: 2, cols: 2, w: 100, h: 100})

		if g.ColorPrimaries != 12 || g.ColorTransfer != 1 || g.ColorMatrix != 6 || !g.FullRange {
			t.Errorf("chroma format %d: grid color = %d/%d/%d, full range %v; want 12/1/6, full range",
				cf, g.ColorPrimaries, g.ColorTransfer, g.ColorMatrix, g.FullRange)
		}
	}
}

// TestColorInfoPrecedence holds the rule of ISO/IEC 23008-12: the sequence
// declares a color description in its video usability information, and a colr
// box replaces it whole. An animated HEIC often carries no colr at all, which
// is what made the bitstream's own description worth reading.
func TestColorInfoPrecedence(t *testing.T) {
	pic := &hevc.Picture{ColorPrimaries: 1, ColorTransfer: 13, ColorMatrix: 6, FullRange: true}

	same := func(t *testing.T, got, want ColorInfo) {
		t.Helper()

		if got.Primaries != want.Primaries || got.Transfer != want.Transfer ||
			got.Matrix != want.Matrix || got.FullRange != want.FullRange {
			t.Errorf("got %+v, want %+v", got, want)
		}
	}

	t.Run("no meta", func(t *testing.T) {
		f := &file{}

		same(t, f.colorInfo(nil, pic),
			ColorInfo{Primaries: 1, Transfer: 13, Matrix: 6, FullRange: true})
	})

	t.Run("no picture", func(t *testing.T) {
		f := &file{meta: &metaBox{}}

		same(t, f.colorInfo(nil, nil), ColorInfo{Primaries: 2, Transfer: 2, Matrix: mcUnspec})
	})

	t.Run("colr replaces it", func(t *testing.T) {
		it := &item{id: 1, props: []itemProp{{idx: 0}}}

		f := &file{meta: &metaBox{
			primary: 1,
			items:   map[uint32]*item{1: it},
			order:   []uint32{1},
			props: []property{{
				typ:  "colr",
				colr: &colorInfo{hasNCLX: true, primaries: 9, transfer: 16, matrix: 9},
			}},
		}}

		same(t, f.colorInfo(it, pic), ColorInfo{Primaries: 9, Transfer: 16, Matrix: 9})
	})

	t.Run("auto-correct keeps the bitstream's full range", func(t *testing.T) {
		it := &item{id: 1, props: []itemProp{{idx: 0}}}
		limited := &colorInfo{hasNCLX: true, primaries: 1, transfer: 13, matrix: 6}

		f := &file{meta: &metaBox{
			primary: 1,
			items:   map[uint32]*item{1: it},
			order:   []uint32{1},
			props:   []property{{typ: "colr", colr: limited}},
		}}

		same(t, f.colorInfo(it, pic), ColorInfo{Primaries: 1, Transfer: 13, Matrix: 6})

		f.autoCorrect = true
		same(t, f.colorInfo(it, pic), ColorInfo{Primaries: 1, Transfer: 13, Matrix: 6, FullRange: true})

		// Only limited-over-full is corrected: a limited bitstream stays
		// limited, and a missing picture changes nothing.
		lim := &hevc.Picture{ColorPrimaries: 1, ColorTransfer: 13, ColorMatrix: 6}
		same(t, f.colorInfo(it, lim), ColorInfo{Primaries: 1, Transfer: 13, Matrix: 6})
		same(t, f.colorInfo(it, nil), ColorInfo{Primaries: 1, Transfer: 13, Matrix: 6})
	})

	t.Run("end to end", func(t *testing.T) {
		data := mustRead(t, "testdata/thumb.heic")

		i := bytes.Index(data, []byte("colrnclx"))
		if i < 0 || data[i+14] != 0x80 {
			t.Fatal("thumb.heic has no full range nclx to patch")
		}

		patched := bytes.Clone(data)
		patched[i+14] = 0

		want, ci, err := DecodeColor(bytes.NewReader(data))
		if err != nil || !ci.FullRange {
			t.Fatalf("original: %v, full range %v", err, ci.FullRange)
		}

		limited, ci, err := DecodeColor(bytes.NewReader(patched))
		if err != nil || ci.FullRange {
			t.Fatalf("patched: %v, full range %v", err, ci.FullRange)
		}

		if bytes.Equal(limited.(*image.NRGBA).Pix, want.(*image.NRGBA).Pix) {
			t.Fatal("a limited colr changed nothing")
		}

		got, ci, err := DecodeColor(bytes.NewReader(patched), Options{AutoCorrect: true})
		if err != nil || !ci.FullRange {
			t.Fatalf("patched with AutoCorrect: %v, full range %v", err, ci.FullRange)
		}

		if !bytes.Equal(got.(*image.NRGBA).Pix, want.(*image.NRGBA).Pix) {
			t.Fatal("AutoCorrect did not restore the bitstream's range")
		}
	})

	t.Run("grid takes its tiles' colr", func(t *testing.T) {
		grid := &item{id: 1, typ: "grid"}
		tile := &item{id: 2, typ: "hvc1", props: []itemProp{{idx: 0}, {idx: 1}}}

		f := &file{meta: &metaBox{
			primary: 1,
			items:   map[uint32]*item{1: grid, 2: tile},
			order:   []uint32{1, 2},
			refs:    []itemRef{{typ: "dimg", from: 1, to: []uint32{2, 2, 2, 2}}},
			props: []property{
				{typ: "colr", colr: &colorInfo{hasNCLX: true, primaries: 9, transfer: 16, matrix: 9}},
				{typ: "colr", colr: &colorInfo{icc: []byte("icc")}},
			},
		}}

		got := f.colorInfo(grid, pic)
		same(t, got, ColorInfo{Primaries: 9, Transfer: 16, Matrix: 9})

		if string(got.ICCP) != "icc" {
			t.Errorf("ICC = %q", got.ICCP)
		}

		grid.props = []itemProp{{idx: 1}}
		got = f.colorInfo(grid, pic)
		same(t, got, ColorInfo{Primaries: 9, Transfer: 16, Matrix: 9})

		grid.props = []itemProp{{idx: 0}}
		tile.props = []itemProp{{idx: 1}}
		got = f.colorInfo(grid, pic)
		same(t, got, ColorInfo{Primaries: 9, Transfer: 16, Matrix: 9})

		if string(got.ICCP) != "icc" {
			t.Errorf("ICC from the tile = %q", got.ICCP)
		}
	})
}

// gridFile writes a grid whose rows by cols references all name one tile item
// of the given size, over a canvas of w by h.
func gridFile(t *testing.T, tile, rows, cols, w, h int) []byte {
	t.Helper()

	enc, err := hevc.NewEncoder(hevc.EncoderOptions{Width: tile, Height: tile, QP: 10, Chroma: hevc.ChromaMono})
	if err != nil {
		t.Fatal(err)
	}

	nals, err := enc.Encode(hevc.Frame{Y: bytes.Repeat([]byte{0xff}, tile*tile), StrideY: tile})
	if err != nil || len(nals) != 4 {
		t.Fatalf("encode: %v, %d NAL units", err, len(nals))
	}

	config, err := marshalHvcC(nals[:3])
	if err != nil {
		t.Fatal(err)
	}

	slice := hevc.MarshalNAL(nals[3])
	sample := append(u32(uint32(len(slice))), slice...)

	grid := concat([]byte{0, 1, byte(rows - 1), byte(cols - 1)}, u32(uint32(w)), u32(uint32(h)))

	refs := concat(u16(2), u16(uint16(rows*cols)))
	for range rows * cols {
		refs = append(refs, u16(1)...)
	}

	meta := func(base uint32) []byte {
		loc := func(id uint16, off, n uint32) []byte {
			return concat(u16(id), u16(0), u16(1), u32(off), u32(n))
		}

		return fullBox("meta", 0, 0, concat(
			fullBox("hdlr", 0, 0, concat(u32(0), []byte("pict"), make([]byte, 13))),
			fullBox("pitm", 0, 0, u16(2)),
			fullBox("iinf", 0, 0, concat(u16(2),
				fullBox("infe", 2, 0, concat(u16(1), u16(0), []byte("hvc1\x00"))),
				fullBox("infe", 2, 0, concat(u16(2), u16(0), []byte("grid\x00"))))),
			fullBox("iloc", 0, 0, concat([]byte{0x44, 0x00}, u16(2),
				loc(1, base, uint32(len(sample))), loc(2, base+uint32(len(sample)), uint32(len(grid))))),
			fullBox("iref", 0, 0, box("dimg", refs)),
			box("iprp", concat(
				box("ipco", concat(
					fullBox("ispe", 0, 0, concat(u32(uint32(tile)), u32(uint32(tile)))),
					box("hvcC", config),
					fullBox("ispe", 0, 0, concat(u32(uint32(w)), u32(uint32(h)))))),
				fullBox("ipma", 0, 0, concat(u32(2), u16(1), []byte{2, 1, 0x82}, u16(2), []byte{1, 3})))),
		))
	}

	ftyp := box("ftyp", []byte("heic\x00\x00\x00\x00mif1heic"))
	base := uint32(len(ftyp) + len(meta(0)) + 8)

	return concat(ftyp, meta(base), box("mdat", concat(sample, grid)))
}

func TestGridTileBounds(t *testing.T) {
	img, err := Decode(bytes.NewReader(gridFile(t, 64, 2, 2, 100, 100)))
	if err != nil || img.Bounds().Dx() != 100 || img.Bounds().Dy() != 100 {
		t.Fatalf("a 2x2 grid of 64 over 100x100: %v, %v", img, err)
	}

	for _, c := range []struct {
		tile, rows, cols, w, h int
	}{
		{64, 2, 2, 129, 100},
		{64, 2, 2, 100, 129},
		{64, 3, 2, 100, 100},
		{64, 2, 3, 100, 100},
		{512, 64, 64, 64, 64},
	} {
		start := time.Now()

		_, err := Decode(bytes.NewReader(gridFile(t, c.tile, c.rows, c.cols, c.w, c.h)), Options{Threads: 1})
		if !errors.Is(err, ErrInvalid) {
			t.Errorf("%dx%d tiles of %d over %dx%d: %v", c.rows, c.cols, c.tile, c.w, c.h, err)
		}

		if d := time.Since(start); d > time.Second {
			t.Errorf("%dx%d tiles of %d over %dx%d took %v", c.rows, c.cols, c.tile, c.w, c.h, d)
		}
	}
}

// TestGridAlphaOfGrid decodes an alpha that is an auxiliary image of the grid
// itself, as macOS writes it: an ellipse over a half transparent left band.
func TestGridAlphaOfGrid(t *testing.T) {
	img, err := Decode(bytes.NewReader(mustRead(t, "testdata/grid_alpha.heic")))
	if err != nil {
		t.Fatal(err)
	}

	n, ok := img.(*image.NRGBA)
	if !ok {
		t.Fatalf("got %T, want *image.NRGBA", img)
	}

	if n.Opaque() {
		t.Fatal("the grid's alpha was dropped")
	}

	for _, c := range []struct {
		x, y   int
		lo, hi uint8
	}{
		{550, 350, 250, 255}, // inside the ellipse
		{150, 20, 0, 5},      // outside it
		{10, 350, 115, 140},  // the half-transparent band
	} {
		if a := n.NRGBAAt(c.x, c.y).A; a < c.lo || a > c.hi {
			t.Errorf("alpha at %d,%d = %d, want %d to %d", c.x, c.y, a, c.lo, c.hi)
		}
	}
}

func TestEncodeVUI(t *testing.T) {
	src := image.NewNRGBA(image.Rect(0, 0, 32, 32))
	for i := range src.Pix {
		src.Pix[i] = byte(i * 7)
	}

	for _, opts := range []EncodeOptions{{}, {Lossless: true}, {BitDepth: 10, Chroma: Chroma444}} {
		b, err := encodeToBytes(src, opts)
		if err != nil {
			t.Fatal(err)
		}

		f, err := parse(memSource(b))
		if err != nil {
			t.Fatal(err)
		}

		it, err := f.primary()
		if err != nil {
			t.Fatal(err)
		}

		pic, err := f.decodeImage(it)
		if err != nil {
			t.Fatal(err)
		}

		if pic.ColorPrimaries != encPrimaries || pic.ColorTransfer != encTransfer ||
			pic.ColorMatrix != encMatrix || !pic.FullRange {
			t.Fatalf("%+v: the bitstream describes color as %d/%d/%d full %v", opts,
				pic.ColorPrimaries, pic.ColorTransfer, pic.ColorMatrix, pic.FullRange)
		}
	}
}
