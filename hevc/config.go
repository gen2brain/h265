package hevc

import "encoding/binary"

// Config is an HEVC decoder configuration record, ISO/IEC 14496-15 8.3.3.1.
type Config struct {
	ChromaFormat   int
	BitDepthLuma   int
	BitDepthChroma int

	// LengthSize is the size in bytes of the length before each NAL unit of a sample.
	LengthSize int

	// NALUnits are the parameter set and SEI NAL units, each with its header, in record order.
	NALUnits [][]byte
}

// ParseConfig parses an hvcC record, as MP4, Matroska and HEIF carry it.
func ParseConfig(b []byte) (*Config, error) {
	if len(b) < 23 || b[0] != 1 {
		return nil, ErrInvalid
	}

	c := &Config{
		ChromaFormat:   int(b[16] & 3),
		BitDepthLuma:   int(b[17]&7) + 8,
		BitDepthChroma: int(b[18]&7) + 8,
		LengthSize:     int(b[21]&3) + 1,
	}

	arrays := int(b[22])
	b = b[23:]

	for range arrays {
		if len(b) < 3 {
			return nil, ErrInvalid
		}

		n := int(binary.BigEndian.Uint16(b[1:]))
		b = b[3:]

		for range n {
			if len(b) < 2 {
				return nil, ErrInvalid
			}

			size := int(binary.BigEndian.Uint16(b))
			if len(b) < 2+size {
				return nil, ErrInvalid
			}

			c.NALUnits = append(c.NALUnits, b[2:2+size])
			b = b[2+size:]
		}
	}

	return c, nil
}
