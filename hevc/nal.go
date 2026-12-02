package hevc

import (
	"bytes"
	"io"
)

// NALType is the nal_unit_type field of a NAL unit header.
type NALType uint8

const (
	NALTrailN NALType = iota
	NALTrailR
	NALTsaN
	NALTsaR
	NALStsaN
	NALStsaR
	NALRadlN
	NALRadlR
	NALRaslN
	NALRaslR
)

const (
	NALBlaWLP NALType = iota + 16
	NALBlaWRadl
	NALBlaNLP
	NALIdrWRadl
	NALIdrNLP
	NALCra
)

const (
	NALVPS NALType = iota + 32
	NALSPS
	NALPPS
	NALAUD
	NALEOS
	NALEOB
	NALFD
	NALPrefixSEI
	NALSuffixSEI
)

// IsVCL reports whether the unit carries a coded slice segment.
func (t NALType) IsVCL() bool {
	return t < 32
}

// IsIDR reports whether the unit starts an instantaneous decoding refresh picture.
func (t NALType) IsIDR() bool {
	return t == NALIdrWRadl || t == NALIdrNLP
}

// IsIRAP reports whether the unit starts an intra random access point picture.
func (t NALType) IsIRAP() bool {
	return t >= NALBlaWLP && t <= NALCra
}

// NALUnit is one parsed NAL unit.
type NALUnit struct {
	Type       NALType
	LayerID    uint8
	TemporalID uint8
	RBSP       []byte

	EPB []uint32

	// Raw is the unit as it was in the stream, with its header.
	Raw []byte

	// Tag is the caller's own label, carried from the first slice of a
	// picture to Picture.Tag through any reordering.
	Tag uint64
}

// ParseNAL parses a single NAL unit with a two-byte header and no framing.
func ParseNAL(data []byte) (NALUnit, bool) {
	nal, ok := parseHeader(data)
	if !ok {
		return NALUnit{}, false
	}

	nal.RBSP, nal.EPB = unescape(data[2:])
	nal.Raw = data

	return nal, true
}

func parseHeader(data []byte) (NALUnit, bool) {
	if len(data) < 2 {
		return NALUnit{}, false
	}

	b0, b1 := data[0], data[1]
	if b0&0x80 != 0 {
		return NALUnit{}, false
	}

	tidPlus1 := b1 & 0x07
	if tidPlus1 == 0 {
		return NALUnit{}, false
	}

	return NALUnit{
		Type:       NALType(b0 >> 1 & 0x3f),
		LayerID:    b0&0x01<<5 | b1>>3,
		TemporalID: tidPlus1 - 1,
	}, true
}

// SplitAnnexB splits a start-code delimited byte stream into NAL units.
func SplitAnnexB(data []byte) []NALUnit {
	var nals []NALUnit

	i, _, ok := startCode(data, 0)
	if !ok {
		return nals
	}

	for i < len(data) {
		next, scStart, found := startCode(data, i)

		end := len(data)
		if found {
			end = scStart
			for end > i && data[end-1] == 0 {
				end--
			}
		}

		if nal, ok := ParseNAL(data[i:end]); ok {
			nals = append(nals, nal)
		}

		if !found {
			break
		}

		i = next
	}

	return nals
}

// SplitHVCC splits length-prefixed NAL units, as framed inside hvcC.
func SplitHVCC(data []byte, lengthSize int) []NALUnit {
	var nals []NALUnit

	if lengthSize < 1 || lengthSize > 4 {
		return nals
	}

	for i := 0; i+lengthSize <= len(data); {
		n := 0
		for j := range lengthSize {
			n = n<<8 | int(data[i+j])
		}

		i += lengthSize
		if n == 0 || i+n > len(data) {
			break
		}

		if nal, ok := ParseNAL(data[i : i+n]); ok {
			nals = append(nals, nal)
		}

		i += n
	}

	return nals
}

func startCode(data []byte, off int) (next, start int, ok bool) {
	for i := off; i+2 < len(data); i++ {
		if data[i] != 0 || data[i+1] != 0 {
			continue
		}

		if data[i+2] == 1 {
			return i + 3, i, true
		}

		if i+3 < len(data) && data[i+2] == 0 && data[i+3] == 1 {
			return i + 4, i, true
		}
	}

	return 0, 0, false
}

func unescape(data []byte) ([]byte, []uint32) {
	if !bytes.Contains(data, []byte{0, 0, 3}) {
		return data, nil
	}

	return unescapeTo(make([]byte, 0, len(data)), nil, data)
}

func unescapeTo(rbsp []byte, epb []uint32, data []byte) ([]byte, []uint32) {
	rbsp, epb = rbsp[:0], epb[:0]

	for i := 0; i < len(data); {
		if i+2 < len(data) && data[i] == 0 && data[i+1] == 0 && data[i+2] == 3 {
			rbsp = append(rbsp, 0, 0)
			epb = append(epb, uint32(i+2))
			i += 3

			continue
		}

		rbsp = append(rbsp, data[i])
		i++
	}

	return rbsp, epb
}

// RBSPOffset converts a payload-relative byte position, as entry point offsets
// count them, into an index into RBSP.
func (n NALUnit) RBSPOffset(off int) int {
	rbsp := off

	for _, p := range n.EPB {
		if int(p) >= off {
			break
		}

		rbsp--
	}

	return rbsp
}

// NALOffset is the inverse of RBSPOffset.
func (n NALUnit) NALOffset(off int) int {
	for _, p := range n.EPB {
		if int(p) <= off {
			off++

			continue
		}

		break
	}

	return off
}

func marshalNAL(typ NALType, layerID, temporalID uint8, rbsp []byte) []byte {
	out := make([]byte, 0, len(rbsp)+2)
	out = append(out,
		byte(typ)<<1|layerID>>5,
		layerID<<3|(temporalID+1)&7,
	)

	return append(out, escapeRBSP(rbsp)...)
}

func MarshalNAL(nal NALUnit) []byte {
	return marshalNAL(nal.Type, nal.LayerID, nal.TemporalID, nal.RBSP)
}

func marshalAnnexB(nals [][]byte) []byte {
	var out []byte

	for _, nal := range nals {
		out = append(out, 0, 0, 0, 1)
		out = append(out, nal...)
	}

	return out
}

func MarshalAnnexB(nals []NALUnit) []byte {
	data := make([][]byte, len(nals))
	for i := range nals {
		data[i] = MarshalNAL(nals[i])
	}

	return marshalAnnexB(data)
}

func marshalHVCC(nals [][]byte, lengthSize int) []byte {
	if lengthSize < 1 || lengthSize > 4 {
		return nil
	}

	var out []byte

	for _, nal := range nals {
		if len(nal) == 0 || uint64(len(nal)) >= 1<<uint(lengthSize*8) {
			return nil
		}

		for i := lengthSize - 1; i >= 0; i-- {
			out = append(out, byte(len(nal)>>uint(i*8)))
		}

		out = append(out, nal...)
	}

	return out
}

func escapeRBSP(rbsp []byte) []byte {
	out := make([]byte, 0, len(rbsp))
	zeros := 0

	for _, b := range rbsp {
		if zeros == 2 && b <= 3 {
			out = append(out, 3)
			zeros = 0
		}

		out = append(out, b)

		if b == 0 {
			zeros++
		} else {
			zeros = 0
		}
	}

	return out
}

// ProfileTierLevel returns the twelve bytes of profile_tier_level, from
// general_profile_space through general_level_idc, out of a sequence parameter
// set RBSP. A container's decoder configuration record repeats them.
func ProfileTierLevel(sps []byte) ([]byte, bool) {
	if len(sps) < 13 {
		return nil, false
	}

	return sps[1:13], true
}

// SPSFormat is the chroma_format_idc and the two sample sizes a sequence
// parameter set declares. A container's decoder configuration record repeats
// them, and a reader that trusts it over the bitstream has to be told the
// truth.
func SPSFormat(sps []byte) (chromaFormat, bitDepthLuma, bitDepthChroma int, ok bool) {
	s, err := parseSPS(sps)
	if err != nil {
		return 0, 0, 0, false
	}

	return int(s.chromaFormatIDC), int(s.bitDepthLuma), int(s.bitDepthChroma), true
}

const maxNALSize = 1 << 26

// NALReader reads NAL units from an Annex B byte stream.
type NALReader struct {
	r     io.Reader
	buf   []byte
	start int
	scan  int
	found bool
	err   error
	rbsp  []byte
	epb   []uint32
	limit int
}

// NewNALReader reads from r, holding about one NAL unit in memory.
func NewNALReader(r io.Reader) *NALReader {
	return &NALReader{r: r, limit: maxNALSize}
}

func (r *NALReader) fill() bool {
	if r.err != nil {
		return false
	}

	if r.start > 0 && r.start >= len(r.buf)/2 {
		n := copy(r.buf, r.buf[r.start:])
		r.buf = r.buf[:n]
		r.scan -= r.start
		r.start = 0
	}

	if len(r.buf) == cap(r.buf) {
		r.buf = append(r.buf, make([]byte, max(4096, len(r.buf)))...)[:len(r.buf)]
	}

	n, err := r.r.Read(r.buf[len(r.buf):cap(r.buf)])
	r.buf = r.buf[:len(r.buf)+n]

	if err != nil {
		r.err = err
	}

	return n > 0 || err == nil
}

// Next is the next NAL unit, valid until the next call; io.EOF after the last.
func (r *NALReader) Next() (NALUnit, error) {
	for !r.found {
		next, _, ok := startCode(r.buf, r.scan)
		if ok {
			r.start, r.scan, r.found = next, next, true

			break
		}

		r.scan = max(len(r.buf)-2, 0)
		r.start = r.scan

		if !r.fill() {
			return NALUnit{}, r.final()
		}
	}

	for {
		next, sc, ok := startCode(r.buf, r.scan)

		if !ok && len(r.buf)-r.start > r.limit {
			r.found = false
			r.scan = max(len(r.buf)-2, r.start)

			return NALUnit{}, ErrInvalid
		}

		if !ok {
			r.scan = max(len(r.buf)-2, r.start)

			if r.fill() {
				continue
			}
		}

		end := len(r.buf)
		if ok {
			end = sc
			for end > r.start && r.buf[end-1] == 0 {
				end--
			}
		}

		data := r.buf[r.start:end]

		if ok {
			r.start, r.scan = next, next
		} else {
			r.start, r.scan, r.found = len(r.buf), len(r.buf), false
		}

		nal, valid := parseHeader(data)
		if !valid {
			if !ok {
				return NALUnit{}, r.final()
			}

			continue
		}

		nal.RBSP, nal.Raw = data[2:], data
		if bytes.Contains(nal.RBSP, []byte{0, 0, 3}) {
			r.rbsp, r.epb = unescapeTo(r.rbsp, r.epb, nal.RBSP)
			nal.RBSP, nal.EPB = r.rbsp, r.epb
		}

		return nal, nil
	}
}

func (r *NALReader) final() error {
	if r.err == io.EOF || r.err == nil {
		return io.EOF
	}

	return r.err
}
