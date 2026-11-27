package hevc

import (
	"bytes"
	"io"
	"time"
)

// Samples is a track of length-prefixed HEVC samples, as a container indexes it.
type Samples interface {
	Len() int
	SampleTime(i int) (pts time.Duration, key bool)
	SampleData(i int, buf []byte) (data, config []byte, err error)
}

// Video decodes a track of samples into pictures in display order.
type Video struct {
	// Decoder decodes the samples. Set its options before the first Next.
	Decoder Decoder

	src    Samples
	next   int
	buf    []byte
	config []byte
	length int
	out    []*Picture
	done   bool
	err    error

	seeking bool
	from    time.Duration
}

// NewVideo prepares s for decoding; it fails unless the first sample has an HEVC configuration.
func NewVideo(s Samples) (*Video, error) {
	if s.Len() == 0 {
		return nil, ErrUnsupported
	}

	_, config, err := s.SampleData(0, nil)
	if err != nil {
		return nil, err
	}

	if _, err := ParseConfig(config); err != nil {
		return nil, ErrUnsupported
	}

	return &Video{src: s}, nil
}

// Seek makes Next continue with the first picture at or after t.
func (v *Video) Seek(t time.Duration) error {
	key, first := -1, -1

	for i := range v.src.Len() {
		at, isKey := v.src.SampleTime(i)
		if !isKey {
			continue
		}

		if first < 0 {
			first = i
		}

		if at <= t {
			key = i
		}
	}

	if key < 0 {
		key = max(first, 0)
	}

	for _, p := range v.out {
		p.Release()
	}

	v.Decoder.Reset()

	v.next = key
	v.config = nil
	v.out = v.out[:0]
	v.done = false
	v.err = nil
	v.from = t
	v.seeking = true

	return nil
}

// Next is the next picture and its presentation time; io.EOF after the last.
func (v *Video) Next() (*Picture, time.Duration, error) {
	for {
		p, at, err := v.take()
		if err != nil || !v.seeking || at >= v.from {
			v.seeking = false

			return p, at, err
		}

		p.Release()
	}
}

func (v *Video) take() (*Picture, time.Duration, error) {
	if v.err != nil {
		return nil, 0, v.err
	}

	for len(v.out) == 0 {
		if v.done {
			return nil, 0, io.EOF
		}

		if v.next == v.src.Len() {
			v.out = v.Decoder.Flush()
			v.done = true

			continue
		}

		v.next++

		if err := v.feed(v.next - 1); err != nil {
			v.err = err

			return nil, 0, err
		}
	}

	p := v.out[0]
	v.out = v.out[1:]

	if p.Tag == 0 || p.Tag > uint64(v.src.Len()) {
		p.Release()
		v.err = ErrInvalid

		return nil, 0, v.err
	}

	pts, _ := v.src.SampleTime(int(p.Tag - 1))

	return p, pts, nil
}

func (v *Video) feed(i int) error {
	data, config, err := v.src.SampleData(i, v.buf)
	if err != nil {
		return err
	}

	v.buf = data

	if v.config == nil || !bytes.Equal(config, v.config) {
		c, err := ParseConfig(config)
		if err != nil {
			return ErrUnsupported
		}

		for _, set := range c.NALUnits {
			if nal, ok := ParseNAL(set); ok {
				if err := v.decode(nal); err != nil {
					return err
				}
			}
		}

		v.config = append(v.config[:0], config...)
		v.length = c.LengthSize
	}

	for b := data; len(b) > 0; {
		if len(b) < v.length {
			return ErrInvalid
		}

		var n uint64
		for _, c := range b[:v.length] {
			n = n<<8 | uint64(c)
		}

		b = b[v.length:]
		if n > uint64(len(b)) {
			return ErrInvalid
		}

		nal, ok := ParseNAL(b[:n])
		b = b[n:]

		if !ok {
			continue
		}

		nal.Tag = uint64(i) + 1

		if err := v.decode(nal); err != nil {
			return err
		}
	}

	return nil
}

func (v *Video) decode(nal NALUnit) error {
	pics, err := v.Decoder.DecodeNAL(nal)
	v.out = append(v.out, pics...)

	return err
}
