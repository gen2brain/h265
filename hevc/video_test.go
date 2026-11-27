package hevc

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"testing"
	"time"
)

type testSamples struct {
	config []byte
	data   [][]byte
	keys   []bool
}

func (s *testSamples) Len() int { return len(s.data) }

func (s *testSamples) SampleTime(i int) (time.Duration, bool) {
	return time.Duration(i) * 40 * time.Millisecond, s.keys[i]
}

func (s *testSamples) SampleData(i int, buf []byte) ([]byte, []byte, error) {
	return append(buf[:0], s.data[i]...), s.config, nil
}

func hvcc(sets [][]byte) []byte {
	c := make([]byte, 23)
	c[0] = 1
	c[16], c[17], c[18], c[21] = 0xfd, 0xf8, 0xf8, 0x0f

	for _, set := range sets {
		c[22]++
		c = append(c, set[0]>>1&0x3f, 0, 1, byte(len(set)>>8), byte(len(set)))
		c = append(c, set...)
	}

	return c
}

func annexBSamples(t *testing.T, data []byte) (*testSamples, []NALUnit) {
	t.Helper()

	s := &testSamples{}
	nals := SplitAnnexB(data)

	var sets [][]byte

	open := false

	for i := range nals {
		nal := &nals[i]

		switch {
		case nal.Type >= NALVPS && nal.Type <= NALPPS:
			sets = append(sets, MarshalNAL(*nal))

			continue
		case nal.Type == NALAUD:
			continue
		}

		first := nal.Type.IsVCL() && nal.RBSP[0]&0x80 != 0
		if (first || nal.Type == NALPrefixSEI) && !open || len(s.data) == 0 {
			s.data = append(s.data, nil)
			s.keys = append(s.keys, false)
		}

		open = nal.Type == NALPrefixSEI
		if first {
			s.keys[len(s.keys)-1] = nal.Type.IsIRAP()
		}

		raw := MarshalNAL(*nal)
		s.data[len(s.data)-1] = binary.BigEndian.AppendUint32(s.data[len(s.data)-1], uint32(len(raw)))
		s.data[len(s.data)-1] = append(s.data[len(s.data)-1], raw...)
		nal.Tag = uint64(len(s.data))
	}

	s.config = hvcc(sets)

	return s, nals
}

func TestVideo(t *testing.T) {
	s, nals := annexBSamples(t, mustRead(t, "testdata/inter_b.h265"))

	var d Decoder

	var want [][]byte
	var tags []uint64

	for _, nal := range nals {
		out, err := d.DecodeNAL(nal)
		if err != nil {
			t.Fatal(err)
		}

		for _, p := range out {
			want = append(want, planarYUV(p))
			tags = append(tags, p.Tag)
		}
	}

	for _, p := range d.Flush() {
		want = append(want, planarYUV(p))
		tags = append(tags, p.Tag)
	}

	v, err := NewVideo(s)
	if err != nil {
		t.Fatal(err)
	}

	reordered := false

	for k := 0; ; k++ {
		p, at, err := v.Next()
		if errors.Is(err, io.EOF) {
			if k != len(want) {
				t.Fatalf("%d pictures, want %d", k, len(want))
			}

			break
		}

		if err != nil {
			t.Fatal(err)
		}

		if k >= len(want) || !bytes.Equal(planarYUV(p), want[k]) {
			t.Fatalf("picture %d differs", k)
		}

		if at != time.Duration(tags[k]-1)*40*time.Millisecond {
			t.Fatalf("picture %d at %v, its sample is %d", k, at, tags[k]-1)
		}

		reordered = reordered || tags[k] != uint64(k)+1
		p.Release()
	}

	if !reordered {
		t.Error("the stream shows its pictures in decode order")
	}

	from := time.Duration(len(s.data)/2) * 40 * time.Millisecond
	if err := v.Seek(from); err != nil {
		t.Fatal(err)
	}

	p, at, err := v.Next()
	if err != nil {
		t.Fatal(err)
	}

	k := 0
	for k < len(tags) && time.Duration(tags[k]-1)*40*time.Millisecond < from {
		k++
	}

	if at < from || k == len(want) || !bytes.Equal(planarYUV(p), want[k]) {
		t.Errorf("seek to %v gave the picture at %v", from, at)
	}
}

func TestParseConfig(t *testing.T) {
	sets := [][]byte{{0x40, 1, 2}, {0x42, 1, 3, 4}, {0x44, 1, 5}}

	c, err := ParseConfig(hvcc(sets))
	if err != nil {
		t.Fatal(err)
	}

	if c.ChromaFormat != 1 || c.BitDepthLuma != 8 || c.BitDepthChroma != 8 || c.LengthSize != 4 || len(c.NALUnits) != 3 {
		t.Fatalf("parsed %+v", c)
	}

	for i, set := range sets {
		if !bytes.Equal(c.NALUnits[i], set) {
			t.Errorf("NAL unit %d is %x, want %x", i, c.NALUnits[i], set)
		}
	}

	full := hvcc(sets)
	for n := range len(full) {
		if _, err := ParseConfig(full[:n]); err == nil {
			t.Errorf("a record cut to %d bytes parsed", n)
		}
	}
}
