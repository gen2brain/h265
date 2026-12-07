/*
Package hevc decodes an HEVC (H.265) bitstream, and encodes an intra-only one.

[Decoder.DecodeNAL] takes one NAL unit at a time and returns the pictures that
are ready. A picture is finished by the slice that completes it, but a stream
that codes out of display order is held back by sps_max_num_reorder_pics and
released by picture order count, so what comes out of a call is not always what
it decoded. [Decoder.Flush] drains what is left at the end of a sequence and
[Decoder.Reset] discards it. A [NALUnit.Tag] on the first slice of a picture
comes back as [Picture.Tag], whatever the reordering.

	var d hevc.Decoder

	for _, nal := range hevc.SplitAnnexB(data) {
		pics, err := d.DecodeNAL(nal)
		if err != nil {
			return err
		}

		for _, p := range pics {
			p.Release()
		}
	}

[SplitAnnexB] frames a start-code delimited stream and [SplitHVCC] a
length-prefixed one.

# Pictures

A [Picture] holds its planes as either 8-bit or 16-bit samples, in Y/Cb/Cr or
Y16/Cb16/Cr16, chosen by the sequence rather than by the plane: both are 16-bit
if either [Picture.BitDepth] or [Picture.BitDepthC] exceeds 8, which 7.4.3.2
allows to differ. Width and Height stay as decoded because prediction reads the
whole plane; CropX, CropY, CropW and CropH are what a caller should display.

[Picture.Release] hands the planes back to the decoder to be reused by a later
picture. It is optional, since a picture that is never released is collected
like any other value, but it keeps a long sequence from allocating a fresh set
of planes per frame. Reading the planes afterwards is a mistake; releasing twice
is not.

# Threading

[Decoder.Threads] bounds the goroutines a picture may be spread over, across
wavefront rows and the loop filter row bands. Zero means GOMAXPROCS and one
decodes serially. A picture without entropy_coding_sync_enabled_flag, or one a
single block wide, is serial whatever the bound.

# Encoding

[Encoder] writes self-contained intra IDR access units from 8-bit 4:2:0 frames
whose dimensions are non-zero and even. A picture that does not fill the coding
grid is padded to it and cropped back by a conformance window. Every frame is
coded on its own, so [Encoder.Flush] never has anything left to return.

	enc, err := hevc.NewEncoder(hevc.EncoderOptions{Width: 1920, Height: 1080, QP: 26})
	if err != nil {
		return err
	}

	nals, err := enc.Encode(hevc.Frame{Y: y, Cb: cb, Cr: cr, StrideY: ys, StrideC: cs})

[MarshalAnnexB] frames the result for a file and [MarshalNAL] writes one unit
for a length-prefixed container, whose configuration record repeats the
[ProfileTierLevel] of the sequence parameter set.

A picture is one slice of 64x64 coding tree blocks, coded as 32x32 units and as
16x16 ones along an edge a 32x32 does not fit. Prediction searches all 35 intra
modes and the 8x8 transform blocks choose between one transform and four.
[EncoderOptions.Lossless] codes the samples as PCM instead and ignores QP.

# Errors

[ErrInvalid] means the bitstream is malformed. [ErrUnsupported] means it is
valid and declares a coding tool this decoder does not implement, which is
refused rather than decoded into a picture that merely looks plausible. Those
tools are cross-component prediction, implicit and explicit RDPCM, and CABAC
bypass alignment; everything else in the range extensions is applied.

A picture that lost a slice, failed partway, or was predicted from a reference
the stream never delivered still comes out, with [Picture.Corrupt] set. NAL
units of a layer other than the base are discarded, as 7.4.2.2 asks of a
single-layer decoder.
*/
package hevc

import (
	"errors"
	"slices"
)

// Decoder decodes a HEVC bitstream one NAL unit at a time.
type Decoder struct {
	// Accel decodes the slices when it is set. Set it before the first NAL unit.
	Accel Accelerator

	accelRefs []*Picture
	accelErr  error

	vps map[uint8]*vps
	sps map[uint32]*sps
	pps map[uint32]*pps

	cur      *Picture
	curOut   bool
	curLsb   uint32
	ctu      *ctuDecoder
	ctuPrev  *ctuDecoder
	prevSlic *sliceHeader

	frameThreads int
	work         *frameWorker
	workers      []*frameWorker
	freeCtu      []*ctuDecoder
	asyncErr     error
	lastTs       int

	dpb            []dpbPicture
	pool           picPool
	threads        int
	frameSizeLimit int
	poc            pocState
	curRPS         refPicSet
	active         *sps

	// 8.1.3: leading pictures associated with an intra random access point
	// that starts decoding reference pictures that were never decoded, and
	// are discarded rather than decoded.
	seenPicture bool
	skipRASL    bool

	maxReorder   int
	maxLatency   int
	maxDecPicBuf int
}

// FrameSizeLimit refuses a sequence whose pictures are larger than n samples,
// with ErrUnsupported. Zero, the default, accepts anything the level allows.
func (d *Decoder) FrameSizeLimit(n int) { d.frameSizeLimit = n }

// DecodeNAL consumes one NAL unit and returns the pictures ready for output,
// in output order. Pictures returned beside an error are good.
func (d *Decoder) DecodeNAL(nal NALUnit) ([]*Picture, error) {
	return d.deliver(d.decodeNAL(nal))
}

func (d *Decoder) decodeNAL(nal NALUnit) ([]*Picture, error) {
	if d.sps == nil {
		d.vps = make(map[uint8]*vps)
		d.sps = make(map[uint32]*sps)
		d.pps = make(map[uint32]*pps)
	}

	if nal.LayerID != 0 {
		return nil, nil
	}

	switch nal.Type {
	case NALVPS:
		v, err := parseVPS(nal.RBSP)
		if err != nil {
			return nil, err
		}

		v.raw = slices.Clone(nal.Raw)
		d.vps[v.id] = v

		return nil, nil

	case NALSPS:
		s, err := parseSPS(nal.RBSP)
		if err != nil {
			return nil, err
		}

		s.raw = slices.Clone(nal.Raw)
		d.sps[s.id] = s

		return nil, nil

	case NALPPS:
		p, err := parsePPS(nal.RBSP)
		if err != nil {
			return nil, err
		}

		p.raw = slices.Clone(nal.Raw)
		d.pps[p.id] = p

		return nil, nil
	}

	if nal.Type == NALEOS || nal.Type == NALEOB {
		d.seenPicture = false

		return nil, nil
	}

	if !nal.Type.IsVCL() {
		return nil, nil
	}

	// 8.1.3 decides NoRaslOutputFlag once per picture, on its first slice.
	if nal.Type.IsIRAP() && len(nal.RBSP) > 0 && nal.RBSP[0]&0x80 != 0 {
		d.skipRASL = !d.seenPicture || nal.Type.IsIDR() ||
			(nal.Type >= NALBlaWLP && nal.Type <= NALBlaNLP)
		d.seenPicture = true
	}

	if d.skipRASL && (nal.Type == NALRaslN || nal.Type == NALRaslR) {
		return nil, nil
	}

	d.seenPicture = true

	return d.decodeSlice(nal)
}

// Flush ends the sequence and returns every picture still held back for
// reordering, in output order. The parameter sets stay; the next picture
// starts a new sequence, as after an end of sequence NAL unit.
func (d *Decoder) Flush() []*Picture {
	out := d.finishPicture()

	for {
		p := d.dpbBump()
		if p == nil {
			break
		}

		out = append(out, p)
	}

	d.endSequence()

	out, _ = d.deliver(out, nil)

	return out
}

// EndPicture completes the picture in progress, which an accelerator cannot
// tell is complete before the next one starts, and returns the pictures that
// are then ready for output.
func (d *Decoder) EndPicture() ([]*Picture, error) {
	return d.deliver(d.finishPicture(), nil)
}

// Reset discards everything but the thread and size limits: the picture in
// progress, the pictures held back for output, the references and the
// parameter sets. Pictures already returned stay valid until released.
func (d *Decoder) Reset() {
	d.stopFilter()
	d.drainWorkers()

	if d.cur != nil {
		if d.Accel != nil {
			_ = d.Accel.End()
		}

		d.cur.release()
	}

	d.clearDPB()

	*d = Decoder{Accel: d.Accel, threads: d.threads, frameSizeLimit: d.frameSizeLimit, frameThreads: d.frameThreads}
}

func (d *Decoder) endSequence() {
	d.stopFilter()
	d.drainWorkers()
	d.cur, d.ctu, d.prevSlic = nil, nil, nil
	d.curRPS, d.poc, d.active = refPicSet{}, pocState{}, nil
	d.seenPicture, d.skipRASL = false, false
	d.clearDPB()
}

// finishPicture runs the loop filters over the picture the decoder has been
// filling, files it in the buffer and applies the additional bumping of
// C.5.2.3.
func (d *Decoder) finishPicture() []*Picture {
	if d.cur == nil {
		return nil
	}

	if d.work != nil {
		d.closeWorker()
		d.dpbStore(d.cur, d.curOut)
		d.cur, d.ctu = nil, nil

		return d.dpbDrain(false)
	}

	if d.Accel != nil {
		if err := d.Accel.End(); err != nil {
			d.cur.Corrupt = true
			d.accelErr = errors.Join(d.accelErr, err)
		}

		d.cur.prog.finish(int(d.ctu.s.picHeightInCtbs))
	} else if d.ctu != nil {
		if !d.ctu.complete() {
			d.cur.Corrupt = true
		}

		d.ctu.finishFilter()
		d.cur.prog.finish(int(d.ctu.s.picHeightInCtbs))
	}

	d.dpbStore(d.cur, d.curOut)

	// ctu is the signal that a picture is in progress; ctuPrev keeps its
	// buffers and its scan tables for the next one.
	d.cur, d.ctu = nil, nil

	return d.dpbDrain(false)
}

func (d *Decoder) decodeSlice(nal NALUnit) ([]*Picture, error) {
	p, first, err := d.ppsForSlice(nal)
	if err != nil {
		return nil, err
	}

	s, ok := d.sps[p.spsID]
	if !ok {
		return nil, ErrInvalid
	}

	// 7.4.3.2.1 activates one pair of parameter sets for the whole picture.
	if !first && d.ctu != nil {
		if p.id != d.ctu.p.id {
			return nil, ErrInvalid
		}

		s, p = d.ctu.s, d.ctu.p
	}

	if n := d.frameSizeLimit; n > 0 &&
		int(s.picWidthInLumaSamples)*int(s.picHeightInLumaSamples) > n {
		return nil, ErrUnsupported
	}

	sh, err := parseSliceHeader(nal.RBSP, nal.Type, s, p)
	if err != nil {
		return nil, err
	}

	if sh.dependentSliceSegment {
		if d.prevSlic == nil {
			return nil, ErrInvalid
		}

		sh.inherit(d.prevSlic)
	} else {
		indep := *sh
		d.prevSlic = &indep
	}

	if err := p.resolveTileGeometry(s); err != nil {
		return nil, err
	}

	var done []*Picture

	if sh.firstSliceSegmentInPic {
		prior := d.cur != nil || len(d.dpb) != 0

		done = append(done, d.finishPicture()...)

		// 8.1.3 and 8.3.1: only a random access point that starts decoding
		// restarts the count; one in mid-stream keeps it.
		noRaslOutput := nal.Type.IsIRAP() && d.skipRASL

		if !noRaslOutput && d.active != nil && !d.active.sameFormat(s) {
			return done, ErrInvalid
		}

		d.active = s

		d.maxReorder = int(s.maxNumReorderPics)
		d.maxLatency = int(s.maxLatencyIncrease)
		d.maxDecPicBuf = int(s.maxDecPicBuffering) + 1

		if noRaslOutput {
			d.poc = pocState{}
		}

		poc := derivePOC(&d.poc, nal.Type, int32(sh.picOrderCntLsb),
			s.log2MaxPocLsb, noRaslOutput)
		d.poc.update(nal.Type, nal.TemporalID, poc, int32(sh.picOrderCntLsb), s.log2MaxPocLsb)

		rps := deriveRefPicSet(poc, s.log2MaxPocLsb, &sh.stRPS, &sh.ltRPS, sh.ltRPS.numSps)
		d.resolveLongTerm(&rps, s.log2MaxPocLsb)

		// C.5.2.2: a random access point that starts decoding either discards
		// the buffer or releases all of it, and a clean one always discards.
		// Otherwise the reference picture set decides what stays.
		switch {
		case noRaslOutput && prior:
			if !sh.noOutputOfPriorPics && nal.Type != NALCra {
				for {
					q := d.dpbBump()
					if q == nil {
						break
					}

					done = append(done, q)
				}
			}

			d.clearDPB()
		default:
			d.dpbMark(&rps)
			d.dpbRemoveUnused()
			done = append(done, d.dpbDrain(true)...)
		}

		if sh.sliceType != sliceI {
			// The references 8.3.3 makes up take slots of their own, so
			// pending output goes out first to leave them room.
			for missing := d.missingRefs(&rps); len(d.dpb)+missing+1 > d.maxDecPicBuf; {
				q := d.dpbBump()
				if q == nil {
					break
				}

				done = append(done, q)
			}

			if err := d.generateUnavailable(&rps, s, p); err != nil {
				return done, err
			}
		}

		d.curRPS = rps

		cur, err := d.newPicture(s, p)
		if err != nil {
			return done, err
		}

		d.cur = cur
		d.cur.POC = int(poc)
		d.cur.Tag = nal.Tag
		d.curLsb = sh.picOrderCntLsb
		d.curOut = sh.picOutputFlag

		if d.Accel != nil {
			d.ctu = &ctuDecoder{s: s, p: p, sh: sh, pic: d.cur, poc: poc}
			d.ctu.buildTileScan()

			if err := d.accelBegin(s, p, sh, poc); err != nil {
				d.cur.release()
				d.cur, d.ctu = nil, nil

				return done, err
			}
		} else if d.frameThreaded() {
			for len(d.workers) >= d.frameCount() {
				d.asyncErr = errors.Join(d.asyncErr, d.reap(true))
			}

			var prev *ctuDecoder
			if n := len(d.freeCtu); n > 0 {
				prev, d.freeCtu = d.freeCtu[n-1], d.freeCtu[:n-1]
			}

			d.ctu = newCTUDecoder(prev, s, p, sh, d.cur)
			d.ctu.threads = d.waveThreads()
			d.ctu.poc = poc
			d.startWorker()
		} else {
			d.ctu = newCTUDecoder(d.ctuPrev, s, p, sh, d.cur)
			d.ctu.threads = d.waveThreads()
			if d.ctu.threads > 1 {
				d.ctu.startFilter()
			}
			d.ctuPrev = d.ctu
			d.ctu.poc = poc
		}
	}

	if d.cur == nil || d.ctu == nil || sh.picOrderCntLsb != d.curLsb {
		return done, ErrInvalid
	}

	ts := int(d.ctu.rsToTs[sh.sliceSegmentAddress])
	if !sh.firstSliceSegmentInPic && ts <= d.lastTs {
		return done, ErrInvalid
	}

	d.lastTs = ts

	// 7.4.7.1 signals the active reference counts and the list modification in
	// every slice header, so the lists belong to the slice, not the picture.
	refs, missing := d.buildRefLists(sh)

	if d.work != nil {
		d.submitSlice(nal, sh, refs, missing)

		return done, nil
	}

	if d.Accel != nil {
		err := d.accelSlice(nal, sh, &refs)
		if err != nil {
			d.cur.Corrupt = true
		}

		return done, err
	}

	d.ctu.sh = sh
	d.ctu.sliceRefs = refs

	for l := range 2 {
		for _, r := range refs.refPics[l] {
			if r != nil && r.Corrupt {
				missing = true
			}
		}
	}

	if missing {
		d.cur.Corrupt = true
	}

	if err := d.ctu.decodeSliceData(nal, sh); err != nil {
		d.cur.Corrupt = true

		return done, err
	}

	if d.ctu.complete() {
		done = append(done, d.finishPicture()...)
	}

	return done, nil
}

func (d *Decoder) newPicture(s *sps, p *pps) (*Picture, error) {
	if d.Accel == nil {
		return newPicture(&d.pool, s), nil
	}

	surface, err := d.Accel.NewSurface(s.accelFormat(p))
	if err != nil {
		return nil, err
	}

	pic := newPictureHeader(s)
	pic.Surface, pic.accel, pic.prog = surface, d.Accel, newProgress()
	pic.refs.Store(1)

	return pic, nil
}

func (d *Decoder) stopFilter() {
	if d.ctu != nil && d.ctu.filt != nil {
		d.ctu.finishFilter()
	}
}

func (d *Decoder) missingRefs(rps *refPicSet) int {
	n := 0

	for _, l := range [][]int32{rps.stCurrBefore, rps.stCurrAfter, rps.ltCurr,
		rps.stFoll, rps.ltFoll} {
		for _, poc := range l {
			if d.dpbFind(poc) == nil {
				n++
			}
		}
	}

	return n
}

// complete reports that every coding tree block of the picture is reconstructed.
func (d *ctuDecoder) complete() bool {
	return d.nextCTU == int(d.s.picWidthInCtbs)*int(d.s.picHeightInCtbs)
}

func (d *Decoder) ppsForSlice(nal NALUnit) (*pps, bool, error) {
	var c getBits
	c.init(nal.RBSP)

	first := c.bit() != 0

	if nal.Type >= NALBlaWLP && nal.Type <= 23 {
		c.bit()
	}

	id := c.ue()
	if c.err {
		return nil, false, ErrInvalid
	}

	p, ok := d.pps[id]
	if !ok {
		return nil, false, ErrInvalid
	}

	return p, first, nil
}

// decodeSliceData is 7.3.8.1. Tiles and wavefronts split the slice segment into
// substreams that each restart the arithmetic decoder at an entry point.
func (d *ctuDecoder) decodeSliceData(nal NALUnit, sh *sliceHeader) error {
	w := int(d.s.picWidthInCtbs)
	total := w * int(d.s.picHeightInCtbs)

	starts := d.substreamStarts(nal, sh)

	d.sliceAddrRs = int(sh.sliceSegmentAddress)
	if sh.dependentSliceSegment {
		d.sliceAddrRs = d.depSliceAddrRs
	} else {
		d.depSliceAddrRs = int(sh.sliceSegmentAddress)
	}

	d.simpleAvail = d.sliceAddrRs == 0 && !d.p.tilesEnabled

	sub := 0

	// 7.4.7.1 orders the segments of a picture in tile scan.
	start := int(d.rsToTs[sh.sliceSegmentAddress])
	if start < d.nextCTU {
		return ErrInvalid
	}

	if start > d.nextCTU {
		d.pic.Corrupt = true
	}

	tileStart := start == 0 || d.tileID[start] != d.tileID[start-1]

	if err := d.startSubstream(nal, sh, starts, sub, tileStart); err != nil {
		return err
	}

	wpp := d.p.entropyCodingSync

	d.sliceLF[d.sliceAddrRs] = sh.loopFilterAcross

	d.slices = append(d.slices, sh)
	cur := int32(len(d.slices) - 1)

	if n := d.waveWorkers(sh, starts, wpp); n > 1 {
		return d.decodeWavefront(nal, sh, starts, cur, n)
	}

	for ts := start; ts < total; ts++ {
		rs := int(d.tsToRs[ts])

		d.ctbSliceAddr[rs] = int32(d.sliceAddrRs)
		d.ctbSlice[rs] = cur
		x := rs % w << d.s.ctbLog2SizeY
		y := rs / w << d.s.ctbLog2SizeY

		if wpp && rs%w == 0 {
			// 9.3.1 syncs from the block above-right, but only when 6.4.1
			// makes it available. A new slice starting on a row boundary has
			// to initialise instead, and so does every row of a picture one
			// block wide, which never has that neighbour at all.
			top := rs - w + 1
			availT := w >= 2 && rs >= w && top >= d.sliceAddrRs &&
				d.tileID[d.rsToTs[rs]] == d.tileID[d.rsToTs[top]]

			oneWide := w < 2 && rs > 0

			switch {
			case availT && d.hasSaved:
				d.c.state = d.saved
			case ts > start || oneWide:
				d.c.initContexts(sh.qpY, sh.sliceType, sh.cabacInit)
			}

			d.qpYPrev = sh.qpY
		}

		if err := d.codingTreeUnit(x, y); err != nil {
			return err
		}

		d.nextCTU = ts + 1

		if wpp && rs%w == 1 {
			d.saved = d.c.state
			d.hasSaved = true
		}

		if d.c.decodeTerminate() != 0 {
			if d.p.dependentSliceSegmentsEnabled {
				d.depSaved = d.c.state
				d.hasDepSaved = true
			}

			return nil
		}

		endOfRow := wpp && rs%w == w-1
		endOfTile := ts+1 < total && d.tileID[ts+1] != d.tileID[ts]

		if endOfRow || endOfTile {
			if d.c.decodeTerminate() == 0 {
				return ErrInvalid
			}

			sub++

			if err := d.startSubstream(nal, sh, starts, sub, false); err != nil {
				return err
			}

			if endOfTile {
				d.c.initContexts(sh.qpY, sh.sliceType, sh.cabacInit)
				d.hasSaved = false
			}

			d.qpYPrev = sh.qpY
		}
	}

	return ErrInvalid
}

// substreamStarts converts the entry point offsets, which count bytes of the
// NAL payload, into indices into the RBSP.
func (d *ctuDecoder) substreamStarts(nal NALUnit, sh *sliceHeader) []int {
	starts := make([]int, 0, len(sh.entryPointOffsets)+1)
	starts = append(starts, sh.dataOffset)

	base := nal.NALOffset(sh.dataOffset)

	for _, off := range sh.entryPointOffsets {
		starts = append(starts, nal.RBSPOffset(base+int(off)))
	}

	return starts
}

// startSubstream is 9.3.1. A dependent slice segment carries on with the
// contexts the previous segment ended with, unless it opens a tile, which
// always initialises them.
func (d *ctuDecoder) startSubstream(nal NALUnit, sh *sliceHeader, starts []int, i int,
	tileStart bool,
) error {
	if i >= len(starts) {
		return ErrInvalid
	}

	if err := d.c.init(nal.RBSP, starts[i]); err != nil {
		return err
	}

	// 8.6.1 restarts qPY_PREV at a slice or a tile, so a dependent segment
	// carrying on inside a tile keeps the quantisation parameter it inherited.
	carry := i == 0 && sh.dependentSliceSegment && d.hasDepSaved && !tileStart

	if i == 0 && !carry {
		d.c.initContexts(sh.qpY, sh.sliceType, sh.cabacInit)
	}

	if carry {
		d.c.state = d.depSaved

		return nil
	}

	d.qpYCur = sh.qpY
	d.qpYPrev = sh.qpY

	return nil
}

// codingTreeUnit is 7.3.8.2.
func (d *ctuDecoder) codingTreeUnit(x, y int) error {
	if d.sh.saoLuma || d.sh.saoChroma {
		d.parseSAO(x, y)
	}

	if err := d.codingQuadtree(x, y, int(d.s.ctbLog2SizeY), 0); err != nil {
		return err
	}

	d.ctbDone(y >> d.s.ctbLog2SizeY)

	return nil
}

type sliceRefs struct {
	refPOC         [2][]int32
	refLong        [2][]bool
	refPics        [2][]*Picture
	colPic         *Picture
	noBackwardPred bool
}

func (d *Decoder) buildRefLists(sh *sliceHeader) (r sliceRefs, missing bool) {
	for l := range 2 {
		if sh.sliceType == sliceI || (l == 1 && sh.sliceType != sliceB) {
			continue
		}

		active := int(sh.numRefIdxL0Active)
		entries := sh.listModification.listEntryL0
		modify := sh.listModification.flagL0

		if l == 1 {
			active = int(sh.numRefIdxL1Active)
			entries = sh.listModification.listEntryL1
			modify = sh.listModification.flagL1
		}

		pocs := buildRefPicList(&d.curRPS, active, modify, entries, l == 1)

		r.refPOC[l] = pocs
		r.refPics[l] = make([]*Picture, len(pocs))
		r.refLong[l] = make([]bool, len(pocs))

		for i, p := range pocs {
			ref := d.dpbFind(p)
			r.refPics[l][i] = ref
			r.refLong[l][i] = d.dpbLongTerm(p)

			if ref == nil {
				missing = true
			}
		}
	}

	r.noBackwardPred = true

	for l := range 2 {
		for _, p := range r.refPOC[l] {
			if p > int32(d.ctu.poc) {
				r.noBackwardPred = false
			}
		}
	}

	if sh.temporalMvp {
		l := 1
		if sh.collocatedFromL0 {
			l = 0
		}

		if int(sh.collocatedRefIdx) < len(r.refPics[l]) {
			r.colPic = r.refPics[l][sh.collocatedRefIdx]
		}
	}

	return r, missing
}
