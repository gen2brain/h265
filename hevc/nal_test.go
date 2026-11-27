package hevc

import (
	"bytes"
	"errors"
	"io"
	"math/rand/v2"
	"slices"
	"testing"
)

func testNALHeader(t NALType, layerID, temporalID uint8) []byte {
	return []byte{
		byte(t)&0x3f<<1 | layerID>>5&0x01,
		layerID&0x1f<<3 | (temporalID+1)&0x07,
	}
}

func TestNALHeader(t *testing.T) {
	tests := []struct {
		typ  NALType
		want []byte
	}{
		{NALVPS, []byte{0x40, 0x01}},
		{NALSPS, []byte{0x42, 0x01}},
		{NALIdrWRadl, []byte{0x26, 0x01}},
	}

	for _, tt := range tests {
		if got := testNALHeader(tt.typ, 0, 0); !bytes.Equal(got, tt.want) {
			t.Fatalf("header %d = %#x, want %#x", tt.typ, got, tt.want)
		}

		nal, ok := ParseNAL(append(tt.want, 0xaa))
		if !ok {
			t.Fatalf("header %d did not parse", tt.typ)
		}

		if nal.Type != tt.typ || nal.LayerID != 0 || nal.TemporalID != 0 {
			t.Fatalf("got %+v, want type %d", nal, tt.typ)
		}
	}
}

func TestParseNALLayerTemporal(t *testing.T) {
	nal, ok := ParseNAL(append(testNALHeader(NALTrailR, 37, 5), 0x00))
	if !ok {
		t.Fatal("did not parse")
	}

	if nal.Type != NALTrailR || nal.LayerID != 37 || nal.TemporalID != 5 {
		t.Fatalf("got %+v", nal)
	}
}

func TestMarshalNAL(t *testing.T) {
	rbsp := []byte{0x12, 0, 0, 0, 0, 1, 0, 0, 3, 0xff}
	data := marshalNAL(NALTrailR, 37, 5, rbsp)

	nal, ok := ParseNAL(data)
	if !ok {
		t.Fatal("ParseNAL failed")
	}

	if nal.Type != NALTrailR || nal.LayerID != 37 || nal.TemporalID != 5 {
		t.Fatalf("header = %+v", nal)
	}

	if !bytes.Equal(nal.RBSP, rbsp) {
		t.Fatalf("RBSP = %#x, want %#x", nal.RBSP, rbsp)
	}
}

func TestMarshalFraming(t *testing.T) {
	nals := [][]byte{
		marshalNAL(NALVPS, 0, 0, []byte{0, 0, 1}),
		marshalNAL(NALSPS, 0, 0, []byte{0x12, 0x34}),
	}

	annexB := SplitAnnexB(marshalAnnexB(nals))
	if len(annexB) != len(nals) || annexB[0].Type != NALVPS || annexB[1].Type != NALSPS {
		t.Fatalf("Annex B = %+v", annexB)
	}

	for lengthSize := 1; lengthSize <= 4; lengthSize++ {
		hvcc := SplitHVCC(marshalHVCC(nals, lengthSize), lengthSize)
		if len(hvcc) != len(nals) || hvcc[0].Type != NALVPS || hvcc[1].Type != NALSPS {
			t.Fatalf("hvcC length %d = %+v", lengthSize, hvcc)
		}
	}

	if marshalHVCC(nals, 0) != nil || marshalHVCC(nals, 5) != nil {
		t.Fatal("invalid hvcC length size accepted")
	}
}

func TestParseNALMalformed(t *testing.T) {
	if _, ok := ParseNAL([]byte{0x40}); ok {
		t.Fatal("short header parsed")
	}

	if _, ok := ParseNAL([]byte{0xc0, 0x01}); ok {
		t.Fatal("forbidden zero bit parsed")
	}

	if _, ok := ParseNAL([]byte{0x40, 0x00}); ok {
		t.Fatal("zero temporal id plus one parsed")
	}
}

func TestSplitAnnexB(t *testing.T) {
	var data []byte

	data = append(data, 0x00, 0x00, 0x00, 0x01)
	data = append(data, testNALHeader(NALVPS, 0, 0)...)
	data = append(data, 0xaa, 0xbb, 0xcc)
	data = append(data, 0x00, 0x00, 0x01)
	data = append(data, testNALHeader(NALSPS, 0, 0)...)
	data = append(data, 0xdd, 0xee)

	nals := SplitAnnexB(data)
	if len(nals) != 2 {
		t.Fatalf("got %d NAL units", len(nals))
	}

	if nals[0].Type != NALVPS || !bytes.Equal(nals[0].RBSP, []byte{0xaa, 0xbb, 0xcc}) {
		t.Fatalf("got %+v", nals[0])
	}

	if nals[1].Type != NALSPS || !bytes.Equal(nals[1].RBSP, []byte{0xdd, 0xee}) {
		t.Fatalf("got %+v", nals[1])
	}
}

func TestSplitAnnexBTrailingZeros(t *testing.T) {
	var data []byte

	data = append(data, 0x00, 0x00, 0x01)
	data = append(data, testNALHeader(NALPPS, 0, 0)...)
	data = append(data, 0x11, 0x00, 0x00)
	data = append(data, 0x00, 0x00, 0x01)
	data = append(data, testNALHeader(NALIdrNLP, 0, 0)...)
	data = append(data, 0x22)

	nals := SplitAnnexB(data)
	if len(nals) != 2 {
		t.Fatalf("got %d NAL units", len(nals))
	}

	if !bytes.Equal(nals[0].RBSP, []byte{0x11}) {
		t.Fatalf("trailing zeros kept: %#x", nals[0].RBSP)
	}
}

func TestSplitHVCC(t *testing.T) {
	data := []byte{
		0x00, 0x00, 0x00, 0x06,
		0x40, 0x01,
		0x00, 0x00, 0x00, 0x00,
	}

	nals := SplitHVCC(data, 4)
	if len(nals) != 1 || nals[0].Type != NALVPS {
		t.Fatalf("got %+v", nals)
	}

	if got := SplitHVCC(data, 0); got != nil {
		t.Fatal("zero length size accepted")
	}

	if got := SplitHVCC(data, 5); got != nil {
		t.Fatal("oversized length size accepted")
	}

	if got := SplitHVCC(data[:8], 4); got != nil {
		t.Fatal("truncated payload accepted")
	}
}

func TestUnescape(t *testing.T) {
	tests := []struct {
		in   []byte
		want []byte
		epb  []uint32
	}{
		{[]byte{0x01, 0x02, 0x03}, []byte{0x01, 0x02, 0x03}, nil},
		{[]byte{0x00, 0x00, 0x03, 0x01}, []byte{0x00, 0x00, 0x01}, []uint32{2}},
		{[]byte{0x00, 0x00, 0x03}, []byte{0x00, 0x00}, []uint32{2}},
		{
			[]byte{0xaa, 0x00, 0x00, 0x03, 0x00, 0x00, 0x00, 0x03, 0x01},
			[]byte{0xaa, 0x00, 0x00, 0x00, 0x00, 0x00, 0x01},
			[]uint32{3, 7},
		},
	}

	for _, tt := range tests {
		got, epb := unescape(tt.in)

		if !bytes.Equal(got, tt.want) {
			t.Fatalf("unescape(%#x) = %#x, want %#x", tt.in, got, tt.want)
		}

		if !slices.Equal(epb, tt.epb) {
			t.Fatalf("unescape(%#x) epb = %v, want %v", tt.in, epb, tt.epb)
		}
	}
}

func TestNALTypeClass(t *testing.T) {
	if !NALTrailR.IsVCL() || !NALCra.IsVCL() || NALVPS.IsVCL() {
		t.Fatal("IsVCL")
	}

	if !NALIdrNLP.IsIDR() || NALCra.IsIDR() {
		t.Fatal("IsIDR")
	}

	if !NALCra.IsIRAP() || !NALBlaWLP.IsIRAP() || NALTrailR.IsIRAP() {
		t.Fatal("IsIRAP")
	}
}

// TestRBSPOffsetRoundTrip checks the two offset conversions against a direct
// count, over payloads dense enough in emulation prevention bytes that an
// error in the running total shows up. Entry point offsets are converted with
// these, so being off by one silently starts a substream in the wrong place.
func TestRBSPOffsetRoundTrip(t *testing.T) {
	r := rand.New(rand.NewPCG(21, 22))

	for range 200 {
		payload := make([]byte, 1+r.IntN(300))
		for i := range payload {
			// Mostly zeros, so escaping happens constantly.
			if r.IntN(4) != 0 {
				payload[i] = 0
			} else {
				payload[i] = byte(r.IntN(256))
			}
		}

		nal := append([]byte{0x28, 0x01}, escapeRBSP(payload)...)

		u, ok := ParseNAL(nal)
		if !ok {
			t.Fatal("ParseNAL failed")
		}

		if !bytes.Equal(u.RBSP, payload) {
			t.Fatalf("unescape round trip failed")
		}

		epb := u.EPB
		escaped := nal[2:]

		for off := range len(escaped) + 1 {
			want := off
			for _, p := range epb {
				if int(p) < off {
					want--
				}
			}

			if got := u.RBSPOffset(off); got != want {
				t.Fatalf("RBSPOffset(%d) = %d, want %d (epb %v)", off, got, want, epb)
			}
		}

		for off := range len(payload) + 1 {
			if got := u.RBSPOffset(u.NALOffset(off)); got != off {
				t.Fatalf("NALOffset then RBSPOffset of %d gave %d", off, got)
			}
		}
	}
}

type chunkReader struct {
	data []byte
	rng  *rand.Rand
	max  int
}

func (c *chunkReader) Read(p []byte) (int, error) {
	if len(c.data) == 0 {
		return 0, io.EOF
	}

	n := min(len(p), len(c.data), 1+c.rng.IntN(c.max))
	copy(p, c.data[:n])
	c.data = c.data[n:]

	return n, nil
}

func readAllNALs(t testing.TB, r *NALReader) []NALUnit {
	var out []NALUnit

	for {
		nal, err := r.Next()
		if err == io.EOF {
			return out
		}

		if err != nil {
			t.Fatalf("NAL %d: %v", len(out), err)
		}

		nal.RBSP = append([]byte(nil), nal.RBSP...)
		nal.EPB = append([]uint32(nil), nal.EPB...)
		out = append(out, nal)
	}
}

func sameNALs(a, b []NALUnit) bool {
	if len(a) != len(b) {
		return false
	}

	for i := range a {
		if a[i].Type != b[i].Type || a[i].LayerID != b[i].LayerID || a[i].TemporalID != b[i].TemporalID ||
			!bytes.Equal(a[i].RBSP, b[i].RBSP) || !slices.Equal(a[i].EPB, b[i].EPB) {
			return false
		}
	}

	return true
}

func TestNALReaderMatchesSplit(t *testing.T) {
	rng := rand.New(rand.NewPCG(41, 42))

	var streams [][]byte

	for _, path := range testdataFiles(t) {
		streams = append(streams, mustRead(t, path))
	}

	streams = append(streams,
		nil, []byte{0, 0}, []byte{0, 0, 1}, []byte{0, 0, 0, 1, 0x40}, []byte{1, 2, 3, 0, 0, 1, 0x26, 1, 0, 0, 3, 1, 0, 0},
		[]byte{0, 0, 1, 0x80, 1, 0, 0, 1, 0x02, 1, 0, 0, 0, 0, 1, 0x02, 0, 7, 0, 0, 1})

	for range 200 {
		b := make([]byte, rng.IntN(400))
		for i := range b {
			b[i] = []byte{0, 0, 0, 1, 3, byte(rng.UintN(256))}[rng.IntN(6)]
		}

		streams = append(streams, b)
	}

	for i, data := range streams {
		want := SplitAnnexB(data)

		for _, chunk := range []int{1, 2, 3, 7, 64, 1 << 20} {
			r := NewNALReader(&chunkReader{data: data, rng: rng, max: chunk})

			if got := readAllNALs(t, r); !sameNALs(got, want) {
				t.Fatalf("stream %d, reads of up to %d bytes: %d units, want %d, or different contents", i, chunk, len(got), len(want))
			}
		}
	}
}

func TestNALReaderLimit(t *testing.T) {
	big := append([]byte{0, 0, 1, 0x26, 1}, bytes.Repeat([]byte{0x55}, 5000)...)
	data := slices.Concat([]byte{0, 0, 1, 0x42, 1, 1, 2}, big, []byte{0, 0, 1, 0x44, 1, 3, 4}, big[:8], []byte{0, 0, 1, 0x4e, 1, 9})

	r := NewNALReader(&chunkReader{data: data, rng: rand.New(rand.NewPCG(1, 1)), max: 512})
	r.limit = 1000

	var kinds []NALType

	errs := 0

	for {
		nal, err := r.Next()
		if err == io.EOF {
			break
		}

		if err != nil {
			if !errors.Is(err, ErrInvalid) {
				t.Fatal(err)
			}

			errs++

			continue
		}

		kinds = append(kinds, nal.Type)
	}

	if want := []NALType{NALSPS, NALPPS, NALIdrWRadl, NALPrefixSEI}; errs != 1 || !slices.Equal(kinds, want) {
		t.Fatalf("%d errors and units %v, want 1 error and %v", errs, kinds, want)
	}

	if cap(r.buf) > 8*1024 {
		t.Fatalf("buffer grew to %d bytes", cap(r.buf))
	}
}

func FuzzNALReader(f *testing.F) {
	for _, path := range testdataFiles(f)[:8] {
		f.Add(mustRead(f, path), uint8(7))
	}

	f.Fuzz(func(t *testing.T, data []byte, chunk uint8) {
		r := NewNALReader(&chunkReader{data: data, rng: rand.New(rand.NewPCG(uint64(chunk), 1)), max: int(chunk) + 1})

		if got, want := readAllNALs(t, r), SplitAnnexB(data); !sameNALs(got, want) {
			t.Fatalf("%d units, want %d, or different contents", len(got), len(want))
		}
	})
}

func TestNALReaderDecodes(t *testing.T) {
	rng := rand.New(rand.NewPCG(43, 44))

	for _, name := range []string{"inter_b.h265", "dep_slices.h265", "ctu64_wpp.h265", "tiles.h265", "realworld_320x240.h265"} {
		data := mustRead(t, "testdata/"+name)

		decode := func(next func() (NALUnit, error)) []byte {
			var d Decoder

			var out []byte

			for {
				nal, err := next()
				if err == io.EOF {
					break
				}

				if err != nil {
					t.Fatal(err)
				}

				pics, err := d.DecodeNAL(nal)
				if err != nil {
					t.Fatalf("%s: %v", name, err)
				}

				for _, p := range pics {
					out = append(out, planarYUV(p)...)
				}
			}

			for _, p := range d.Flush() {
				out = append(out, planarYUV(p)...)
			}

			return out
		}

		nals := SplitAnnexB(data)
		want := decode(func() (NALUnit, error) {
			if len(nals) == 0 {
				return NALUnit{}, io.EOF
			}

			nal := nals[0]
			nals = nals[1:]

			return nal, nil
		})

		r := NewNALReader(&chunkReader{data: data, rng: rng, max: 97})
		if got := decode(r.Next); !bytes.Equal(got, want) || len(want) == 0 {
			t.Errorf("%s: decoding through the reader differs", name)
		}
	}
}
