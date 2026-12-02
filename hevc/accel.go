package hevc

import "slices"

// Accelerator decodes the slice data of pictures in place of the decoder.
type Accelerator interface {
	// NewSurface returns the memory for a picture.
	NewSurface(f AccelFormat) (any, error)
	// FreeSurface takes back a surface nothing needs any more. It may be called from any goroutine.
	FreeSurface(surface any)
	// Begin starts a picture.
	Begin(p *AccelPicture) error
	// Slice adds one slice segment, whose memory is valid during the call.
	Slice(s *AccelSlice) error
	// End completes the picture. Flush and Reset do not return its error.
	End() error
}

// AccelFormat is the format of a sequence's pictures.
type AccelFormat struct {
	Width, Height       int
	ChromaFormat        int
	BitDepth, BitDepthC int
	SeparatePlanes      bool
	RangeExtension      bool
	MaxDecPicBuffering  int
}

// AccelRef is a reference picture.
type AccelRef struct {
	Surface any
	POC     int
	Long    bool
	// Before, After and LongCurr tell which part of the reference picture set of the current picture it is in.
	Before, After, LongCurr bool
}

// AccelParams are the parameters of a picture.
type AccelParams struct {
	Width, Height, POC  int
	ChromaFormatIDC     int
	BitDepth, BitDepthC int
	IRAP, IDR           bool
	FullRange           bool

	SeparatePlanes, PCM, ScalingList, TransformSkip, AMP, StrongIntraSmoothing bool
	SignDataHiding, ConstrainedIntra, CuQpDelta, WeightedPred, WeightedBipred  bool
	TransquantBypass, Tiles, EntropySync, LoopFilterSlices, LoopFilterTiles    bool
	PCMLoopFilterDisabled, ListsModification, LongTermRefs, TemporalMVP        bool
	CabacInit, OutputFlag, DependentSlices, SliceChromaQpOffsets, SAO          bool
	DeblockingOverride, DeblockingDisabled, SliceHeaderExtension               bool

	TransformSkipRotation, TransformSkipContext, ImplicitRdpcm, ExplicitRdpcm bool
	ExtendedPrecision, IntraSmoothingDisabled, HighPrecisionOffsets           bool
	PersistentRice, CabacBypassAlignment, CrossComponentPrediction            bool
	ChromaQpOffsetList                                                        bool

	MaxDecPicBuffering, MaxNumReorder        int
	MaxSubLayers                             int
	PCMBitDepth, PCMBitDepthC                int
	Log2MinCb, Log2Ctb, Log2MinTb, Log2MaxTb int
	Log2MinPCM, Log2MaxPCM                   int
	MaxTrHierarchyIntra, MaxTrHierarchyInter int
	InitQp, DiffCuQpDeltaDepth               int
	CbQpOffset, CrQpOffset                   int
	Log2ParallelMerge, Log2MaxPOCLsb         int
	NumShortTermSets, NumLongTermSPS         int
	NumRefIdxDefault                         [2]int
	BetaOffsetDiv2, TcOffsetDiv2             int
	NumExtraSliceHeaderBits                  int
	ShortTermSetBits, NumDeltaPocsRef        int

	Log2MaxTransformSkipSize, DiffCuChromaQpOffsetDepth int
	Log2SaoOffsetScaleLuma, Log2SaoOffsetScaleChroma    int
	ChromaQpOffsetListLen                               int
	CbQpOffsetList, CrQpOffsetList                      [6]int

	ColumnWidths, RowHeights []uint32

	// Scaling4x4 and the others are the scaling lists in raster order.
	Scaling4x4   [6][16]uint8
	Scaling8x8   [6][64]uint8
	Scaling16x16 [6][64]uint8
	Scaling32x32 [2][64]uint8
	ScalingDC16  [6]uint8
	ScalingDC32  [2]uint8
}

// AccelPicture describes a picture to decode.
type AccelPicture struct {
	Surface any
	// Refs are the reference pictures, those of the current picture first, in the order of its reference picture set.
	Refs   []AccelRef
	Params AccelParams

	// VPSData, SPSData and PPSData are the parameter sets as in the stream.
	VPSData, SPSData, PPSData []byte
}

// AccelSliceParams are the parameters of a slice segment.
type AccelSliceParams struct {
	// HeaderSize is the size of the NAL unit before the slice data without emulation prevention, HeaderEPB the bytes removed from it.
	HeaderSize, HeaderEPB int

	Address, Type, ColorPlane int

	Dependent, SAOLuma, SAOChroma, MVDL1Zero, CabacInit, TemporalMVP bool
	DeblockingDisabled, CollocatedL0, LoopFilterAcross               bool

	CollocatedRefIdx             int
	NumRefIdx                    [2]int
	QpDelta                      int
	CbQpOffset, CrQpOffset       int
	BetaOffsetDiv2, TcOffsetDiv2 int
	MaxNumMergeCand              int
	EntryPoints                  int
	CuChromaQpOffset             bool

	Weighted                   bool
	LumaLog2, ChromaLog2       int
	LumaWeight, LumaOffset     [2][16]int16
	ChromaWeight, ChromaOffset [2][16][2]int16
}

// AccelSlice is one slice segment.
type AccelSlice struct {
	// Data is the NAL unit as in the stream.
	Data   []byte
	Params AccelSliceParams
	// List holds indices into the references of the picture, -1 for one that is missing.
	List [2][]int
}

func (s *sps) rangeExtension() bool {
	return s.transformSkipRotation || s.transformSkipContext || s.implicitRdpcm || s.explicitRdpcm || s.extendedPrecision ||
		s.intraSmoothingDisabled || s.highPrecisionOffsets || s.persistentRiceAdaptation || s.cabacBypassAlignment
}

func (p *pps) rangeExtension() bool {
	return p.crossComponentPrediction || p.chromaQPOffsetList || p.log2MaxTransformSkipSize > 2 ||
		p.log2SaoOffsetScaleLuma != 0 || p.log2SaoOffsetScaleChroma != 0
}

func (s *sps) accelFormat(p *pps) AccelFormat {
	return AccelFormat{
		Width: int(s.picWidthInLumaSamples), Height: int(s.picHeightInLumaSamples),
		ChromaFormat: int(s.chromaFormatIDC), BitDepth: int(s.bitDepthLuma), BitDepthC: int(s.bitDepthChroma),
		SeparatePlanes: s.separateColourPlane, RangeExtension: s.rangeExtension() || p.rangeExtension(),
		MaxDecPicBuffering: int(s.maxDecPicBuffering) + 1,
	}
}

func accelParams(s *sps, p *pps, sh *sliceHeader, poc int32) AccelParams {
	a := AccelParams{
		Width: int(s.picWidthInLumaSamples), Height: int(s.picHeightInLumaSamples), POC: int(poc),
		ChromaFormatIDC: int(s.chromaFormatIDC), BitDepth: int(s.bitDepthLuma), BitDepthC: int(s.bitDepthChroma),
		IRAP: sh.nalType.IsIRAP(), IDR: sh.nalType.IsIDR(), FullRange: s.fullRange,

		SeparatePlanes: s.separateColourPlane, PCM: s.pcmEnabled, ScalingList: s.scalingListEnabled,
		TransformSkip: p.transformSkipEnabled, AMP: s.ampEnabled, StrongIntraSmoothing: s.strongIntraSmoothing,
		SignDataHiding: p.signDataHidingEnabled, ConstrainedIntra: p.constrainedIntraPred, CuQpDelta: p.cuQPDeltaEnabled,
		WeightedPred: p.weightedPred, WeightedBipred: p.weightedBipred, TransquantBypass: p.transquantBypass,
		Tiles: p.tilesEnabled, EntropySync: p.entropyCodingSync,
		LoopFilterSlices: p.loopFilterAcrossSlices, LoopFilterTiles: p.loopFilterAcrossTiles,
		PCMLoopFilterDisabled: s.pcmLoopFilterDisabled, ListsModification: p.listsModificationPresent,
		LongTermRefs: s.longTermRefPicsPresent, TemporalMVP: s.temporalMvpEnabled, CabacInit: p.cabacInitPresent,
		OutputFlag: p.outputFlagPresent, DependentSlices: p.dependentSliceSegmentsEnabled,
		SliceChromaQpOffsets: p.sliceChromaQPOffsets, SAO: s.saoEnabled,
		DeblockingOverride: p.deblockingOverride, DeblockingDisabled: p.deblockingDisabled,
		SliceHeaderExtension: p.sliceHeaderExtensionPresen,

		TransformSkipRotation: s.transformSkipRotation, TransformSkipContext: s.transformSkipContext,
		ImplicitRdpcm: s.implicitRdpcm, ExplicitRdpcm: s.explicitRdpcm, ExtendedPrecision: s.extendedPrecision,
		IntraSmoothingDisabled: s.intraSmoothingDisabled, HighPrecisionOffsets: s.highPrecisionOffsets,
		PersistentRice: s.persistentRiceAdaptation, CabacBypassAlignment: s.cabacBypassAlignment,
		CrossComponentPrediction: p.crossComponentPrediction, ChromaQpOffsetList: p.chromaQPOffsetList,

		MaxDecPicBuffering: int(s.maxDecPicBuffering), MaxNumReorder: int(s.maxNumReorderPics), MaxSubLayers: int(s.maxSubLayersMinus1) + 1,
		PCMBitDepth: int(s.pcmBitDepthLuma), PCMBitDepthC: int(s.pcmBitDepthChroma),
		Log2MinCb: int(s.minCbLog2SizeY), Log2Ctb: int(s.ctbLog2SizeY),
		Log2MinTb: int(s.minTbLog2SizeY), Log2MaxTb: int(s.maxTbLog2SizeY),
		Log2MinPCM: int(s.log2MinPcmCbSize), Log2MaxPCM: int(s.log2MaxPcmCbSize),
		MaxTrHierarchyIntra: int(s.maxTrHierIntra), MaxTrHierarchyInter: int(s.maxTrHierInter),
		InitQp: int(p.initQP), DiffCuQpDeltaDepth: int(p.diffCuQPDeltaDepth),
		CbQpOffset: int(p.cbQPOffset), CrQpOffset: int(p.crQPOffset),
		Log2ParallelMerge: int(p.log2ParallelMergeLevel), Log2MaxPOCLsb: int(s.log2MaxPocLsb),
		NumShortTermSets: len(s.stRPS), NumLongTermSPS: len(s.ltRefPicPocLsb),
		NumRefIdxDefault: [2]int{int(p.numRefIdxL0DefaultActive), int(p.numRefIdxL1DefaultActive)},
		BetaOffsetDiv2:   int(p.betaOffsetDiv2), TcOffsetDiv2: int(p.tcOffsetDiv2),
		NumExtraSliceHeaderBits: int(p.numExtraSliceHeaderBits), ShortTermSetBits: sh.stRPSBits,

		Log2MaxTransformSkipSize: int(p.log2MaxTransformSkipSize), DiffCuChromaQpOffsetDepth: int(p.diffCuChromaQPOffsetDep),
		Log2SaoOffsetScaleLuma: int(p.log2SaoOffsetScaleLuma), Log2SaoOffsetScaleChroma: int(p.log2SaoOffsetScaleChroma),
		ChromaQpOffsetListLen: int(p.chromaQPOffsetListLen),

		ColumnWidths: p.colWidthsInCtbs, RowHeights: p.rowHeightsInCtbs,
	}

	for i := range a.ChromaQpOffsetListLen {
		a.CbQpOffsetList[i], a.CrQpOffsetList[i] = int(p.cbQPOffsetList[i]), int(p.crQPOffsetList[i])
	}

	if !s.scalingListEnabled {
		return a
	}

	l := &s.scalingList
	if p.scalingListPresent {
		l = &p.scalingList
	}

	for m := range 6 {
		copy(a.Scaling4x4[m][:], l.sl[0][m][:16])
		a.Scaling8x8[m] = l.sl[1][m]
		a.Scaling16x16[m] = l.sl[2][m]
		a.ScalingDC16[m] = l.dc[0][m]
	}

	for m := range 2 {
		a.Scaling32x32[m] = l.sl[3][3*m]
		a.ScalingDC32[m] = l.dc[1][3*m]
	}

	if !sh.stRPSFromSPS {
		a.NumDeltaPocsRef = sh.stRPS.refDeltaPocs
	}
	return a
}

func (d *Decoder) accelBegin(s *sps, p *pps, sh *sliceHeader, poc int32) error {
	at := func(l []int32, poc int) int {
		for i, v := range l {
			if int(v) == poc {
				return i
			}
		}

		return -1
	}

	a := &AccelPicture{Surface: d.cur.Surface, Params: accelParams(s, p, sh, poc), SPSData: s.raw, PPSData: p.raw}
	if v := d.vps[s.vpsID]; v != nil {
		a.VPSData = v.raw
	}

	type ranked struct {
		ref  AccelRef
		pic  *Picture
		rank int
	}

	var refs []ranked

	for _, e := range d.dpb {
		if !e.ref {
			continue
		}

		r := ranked{ref: AccelRef{Surface: e.pic.Surface, POC: e.pic.POC, Long: e.longTerm}, pic: e.pic, rank: 3 << 8}

		switch {
		case at(d.curRPS.stCurrBefore, e.pic.POC) >= 0:
			r.ref.Before, r.rank = true, at(d.curRPS.stCurrBefore, e.pic.POC)
		case at(d.curRPS.stCurrAfter, e.pic.POC) >= 0:
			r.ref.After, r.rank = true, 1<<8|at(d.curRPS.stCurrAfter, e.pic.POC)
		case at(d.curRPS.ltCurr, e.pic.POC) >= 0:
			r.ref.LongCurr, r.rank = true, 2<<8|at(d.curRPS.ltCurr, e.pic.POC)
		}

		refs = append(refs, r)
	}

	slices.SortStableFunc(refs, func(a, b ranked) int { return a.rank - b.rank })

	d.accelRefs = d.accelRefs[:0]

	for _, r := range refs {
		d.accelRefs = append(d.accelRefs, r.pic)
		a.Refs = append(a.Refs, r.ref)
	}

	return d.Accel.Begin(a)
}

func (d *Decoder) accelSlice(nal NALUnit, sh *sliceHeader, refs *sliceRefs) error {
	if len(nal.Raw) == 0 {
		return ErrInvalid
	}

	p := d.ctu.p
	w := &sh.weights

	a := &AccelSlice{Data: nal.Raw, Params: AccelSliceParams{
		HeaderSize: 2 + sh.dataOffset, HeaderEPB: nal.NALOffset(sh.dataOffset) - sh.dataOffset,
		Address: int(sh.sliceSegmentAddress), Type: int(sh.sliceType), ColorPlane: int(sh.colourPlaneID),
		Dependent: sh.dependentSliceSegment, SAOLuma: sh.saoLuma, SAOChroma: sh.saoChroma, MVDL1Zero: sh.mvdL1Zero,
		CabacInit: sh.cabacInit, TemporalMVP: sh.temporalMvp, DeblockingDisabled: sh.deblockingDisabled,
		CollocatedL0: sh.collocatedFromL0, LoopFilterAcross: sh.loopFilterAcross,
		CollocatedRefIdx: int(sh.collocatedRefIdx), QpDelta: int(sh.qpDelta),
		CbQpOffset: int(sh.cbQPOffset), CrQpOffset: int(sh.crQPOffset),
		BetaOffsetDiv2: int(sh.betaOffsetDiv2), TcOffsetDiv2: int(sh.tcOffsetDiv2),
		MaxNumMergeCand: int(sh.maxNumMergeCand), EntryPoints: len(sh.entryPointOffsets), CuChromaQpOffset: sh.cuChromaQPOffset,

		Weighted: p.weightedPred && sh.sliceType == sliceP || p.weightedBipred && sh.sliceType == sliceB,
		LumaLog2: int(w.lumaLog2Denom), ChromaLog2: int(w.chromaLog2Denom),
		LumaWeight: w.lumaWeight, LumaOffset: w.lumaOffset, ChromaWeight: w.chromaWeight, ChromaOffset: w.chromaOffset,
	}}

	if sh.sliceType != sliceI {
		a.Params.NumRefIdx[0] = int(sh.numRefIdxL0Active)
	}

	if sh.sliceType == sliceB {
		a.Params.NumRefIdx[1] = int(sh.numRefIdxL1Active)
	}

	for l := range 2 {
		for _, r := range refs.refPics[l] {
			k := -1

			for i, q := range d.accelRefs {
				if r != nil && q == r {
					k = i
				}
			}

			a.List[l] = append(a.List[l], k)
		}
	}

	return d.Accel.Slice(a)
}
