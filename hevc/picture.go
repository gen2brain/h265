package hevc

import (
	"sync"
	"sync/atomic"
	"time"
)

// Picture is one decoded picture. Planes hold either 8-bit or 16-bit samples
// depending on the bit depth, with Stride in samples.
type Picture struct {
	Width, Height int

	// CropW and CropH are the dimensions after the conformance window, which
	// is what a caller should display. Width and Height stay as decoded,
	// since prediction reads the whole plane.
	CropX, CropY int
	CropW, CropH int

	ChromaFormat int

	// BitDepth and BitDepthC are the luma and chroma sample depths, which
	// 7.4.3.2 lets differ. Both planes are stored 16-bit if either exceeds 8.
	BitDepth  int
	BitDepthC int

	// ColorPrimaries, ColorTransfer, ColorMatrix and FullRange are what the
	// sequence declares in its video usability information, as the code points
	// of ISO/IEC 23091-2. All three are 2, unspecified, when it declares none.
	ColorPrimaries uint16
	ColorTransfer  uint16
	ColorMatrix    uint16
	FullRange      bool

	// SARWidth and SARHeight are the sample aspect ratio, 0:0 when unspecified.
	SARWidth, SARHeight int

	// FrameDuration is one tick of the VUI timing, 0 when the stream has none.
	FrameDuration time.Duration

	POC int

	// Tag is the NALUnit.Tag of the picture's first slice.
	Tag uint64

	// Corrupt reports a lost or failed slice, or prediction from a reference
	// that was missing or itself corrupt.
	Corrupt bool

	Y, Cb, Cr       []uint8
	Y16, Cb16, Cr16 []uint16

	// Surface is the accelerator's memory, which holds the picture instead of the planes.
	Surface any

	StrideY, StrideC int
	WidthC, HeightC  int

	Col  []colMotion
	ColW int

	pool     *picPool
	refs     atomic.Int32
	released bool
	prog     *picProgress
	accel    Accelerator
}

type picProgress struct {
	mu     sync.Mutex
	cond   sync.Cond
	motion atomic.Int32
	final  atomic.Int32
	done   bool
}

func newProgress() *picProgress {
	g := &picProgress{}
	g.cond.L = &g.mu

	return g
}

func (g *picProgress) set(v *atomic.Int32, n int) {
	g.mu.Lock()
	v.Store(int32(n))
	g.cond.Broadcast()
	g.mu.Unlock()
}

func (g *picProgress) finish(rows int) {
	g.mu.Lock()
	g.motion.Store(int32(rows))
	g.final.Store(int32(rows))
	g.done = true
	g.cond.Broadcast()
	g.mu.Unlock()
}

func (g *picProgress) wait(v *atomic.Int32, n int) {
	if int(v.Load()) >= n {
		return
	}

	g.mu.Lock()
	for int(v.Load()) < n && !g.done {
		g.cond.Wait()
	}
	g.mu.Unlock()
}

func (g *picProgress) waitDone() {
	g.mu.Lock()
	for !g.done {
		g.cond.Wait()
	}
	g.mu.Unlock()
}

// Release hands the picture's memory back to the decoder that produced it, to
// be reused by a later picture. It is optional: one that is never released is
// collected as any other value would be. Reading the planes afterwards is a
// mistake; releasing twice is not, and does nothing.
func (p *Picture) Release() {
	if p == nil || p.released {
		return
	}

	p.released = true
	p.release()
}

func (p *Picture) acquire() {
	if p != nil {
		p.refs.Add(1)
	}
}

func (p *Picture) release() {
	if p == nil || p.refs.Load() == 0 || p.refs.Add(-1) > 0 {
		return
	}

	if p.accel != nil {
		p.accel.FreeSurface(p.Surface)
		p.Surface = nil

		return
	}

	g := p.geom()

	b := picBufs{
		col: p.Col,
		y:   p.Y, cb: p.Cb, cr: p.Cr,
		y16: p.Y16, cb16: p.Cb16, cr16: p.Cr16,
	}

	pool := p.pool
	p.pool = nil

	// Dropping the planes turns a read after release into a panic rather than
	// a later picture's samples.
	p.Col = nil
	p.Y, p.Cb, p.Cr = nil, nil, nil
	p.Y16, p.Cb16, p.Cr16 = nil, nil, nil

	pool.put(g, b)
}

// picBufs is the sample memory of one picture, the only part worth recycling.
type picBufs struct {
	col             []colMotion
	y, cb, cr       []uint8
	y16, cb16, cr16 []uint16
}

// picGeom is everything that fixes a picture's buffer sizes, so a recycled one
// needs no reallocation.
type picGeom struct {
	strideY, height  int
	strideC, heightC int
	colLen           int
	deep             bool
}

func (p *Picture) geom() picGeom {
	return picGeom{
		strideY: p.StrideY, height: p.Height,
		strideC: p.StrideC, heightC: p.HeightC,
		colLen: len(p.Col),
		deep:   p.Y16 != nil,
	}
}

// picPoolDepth bounds how many pictures are kept across every shape, so a
// sequence that changes resolution cannot make the pool grow without end.
const picPoolDepth = 8

// picPool holds the pictures nobody references any more. A decoder keeps one,
// so everything it recycles came from the same sequence.
type picPool struct {
	mu   sync.Mutex
	free []cachedPicture
}

type cachedPicture struct {
	geom picGeom
	bufs picBufs
}

func (pl *picPool) get(g picGeom) (picBufs, bool) {
	if pl == nil {
		return picBufs{}, false
	}

	pl.mu.Lock()
	defer pl.mu.Unlock()

	for i := len(pl.free) - 1; i >= 0; i-- {
		if pl.free[i].geom != g {
			continue
		}

		b := pl.free[i].bufs
		last := len(pl.free) - 1
		pl.free[i] = pl.free[last]
		pl.free[last] = cachedPicture{}
		pl.free = pl.free[:last]

		return b, true
	}

	return picBufs{}, false
}

func (pl *picPool) put(g picGeom, b picBufs) {
	if pl == nil {
		return
	}

	pl.mu.Lock()
	defer pl.mu.Unlock()

	if len(pl.free) < picPoolDepth {
		pl.free = append(pl.free, cachedPicture{g, b})

		return
	}

	for i := range pl.free {
		if pl.free[i].geom != g {
			pl.free[i] = cachedPicture{g, b}

			return
		}
	}
}

func newPicture(pool *picPool, s *sps) *Picture {
	p := newPictureHeader(s)

	g := picGeom{
		strideY: p.StrideY, height: p.Height,
		strideC: p.StrideC, heightC: p.HeightC,
		colLen: p.ColW * ((p.Height + 15) / 16),
		deep:   max(s.bitDepthLuma, s.bitDepthChroma) > 8,
	}

	// A recycled picture keeps only its buffers; everything derived from the
	// sequence has already been filled in above, and the samples are zeroed so
	// a reused one is indistinguishable from a fresh one.
	if r, ok := pool.get(g); ok {
		p.Col, p.Y, p.Cb, p.Cr = r.col, r.y, r.cb, r.cr
		p.Y16, p.Cb16, p.Cr16 = r.y16, r.cb16, r.cr16

		clear(p.Col)
		clear(p.Y)
		clear(p.Cb)
		clear(p.Cr)
		clear(p.Y16)
		clear(p.Cb16)
		clear(p.Cr16)

		p.pool, p.prog = pool, newProgress()
		p.refs.Store(1)

		return p
	}

	p.pool, p.prog = pool, newProgress()
	p.refs.Store(1)

	p.Col = make([]colMotion, g.colLen)

	if g.deep {
		p.Y16 = make([]uint16, p.StrideY*p.Height)
		p.Cb16 = make([]uint16, p.StrideC*p.HeightC)
		p.Cr16 = make([]uint16, p.StrideC*p.HeightC)

		return p
	}

	p.Y = make([]uint8, p.StrideY*p.Height)
	p.Cb = make([]uint8, p.StrideC*p.HeightC)
	p.Cr = make([]uint8, p.StrideC*p.HeightC)

	return p
}

func newPictureHeader(s *sps) *Picture {
	p := &Picture{
		Width:        int(s.picWidthInLumaSamples),
		Height:       int(s.picHeightInLumaSamples),
		ChromaFormat: int(s.chromaFormatIDC),
		BitDepth:     int(s.bitDepthLuma),
		BitDepthC:    int(s.bitDepthChroma),

		ColorPrimaries: s.colourPrimaries,
		ColorTransfer:  s.transferChar,
		ColorMatrix:    s.matrixCoeffs,
		FullRange:      s.fullRange,

		SARWidth:  s.sarWidth,
		SARHeight: s.sarHeight,
	}

	if s.numUnitsInTick != 0 && s.timeScale != 0 {
		p.FrameDuration = time.Duration(uint64(s.numUnitsInTick) * uint64(time.Second) / uint64(s.timeScale))
	}

	p.CropX = int(s.confWinLeft) * s.subWidthC
	p.CropY = int(s.confWinTop) * s.subHeightC
	p.CropW = int(s.croppedWidth())
	p.CropH = int(s.croppedHeight())

	p.StrideY = p.Width
	p.WidthC = p.Width / s.subWidthC
	p.HeightC = p.Height / s.subHeightC
	p.StrideC = p.WidthC

	if s.chromaFormatIDC == 0 {
		p.WidthC, p.HeightC, p.StrideC = 0, 0, 0
	}

	p.ColW = (p.Width + 15) / 16

	return p
}

// deep reports whether the planes hold 16-bit samples.
func (p *Picture) deep() bool {
	return p.Y16 != nil
}

// depth is the sample depth of one component.
func (p *Picture) depth(cIdx int) int {
	if cIdx == 0 {
		return p.BitDepth
	}

	return p.BitDepthC
}

func (p *Picture) plane8(cIdx int) ([]uint8, int) {
	switch cIdx {
	case 0:
		return p.Y, p.StrideY
	case 1:
		return p.Cb, p.StrideC
	default:
		return p.Cr, p.StrideC
	}
}

func (p *Picture) plane16(cIdx int) ([]uint16, int) {
	switch cIdx {
	case 0:
		return p.Y16, p.StrideY
	case 1:
		return p.Cb16, p.StrideC
	default:
		return p.Cr16, p.StrideC
	}
}

// The collocated motion field, subsampled to 16x16 as 8.5.3.2.9 allows.
// Reference pictures are held by POC so the collocated picture's own lists are
// not needed later.
type colMotion struct {
	info    mvInfo
	refPoc  [2]int32
	refLong [2]bool
	intra   bool
}

func (p *Picture) colIndex(x, y int) int {
	return (y>>4)*p.ColW + x>>4
}
