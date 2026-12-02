package hevc

import (
	"errors"
	"runtime"
	"slices"
)

// FrameThreads bounds the pictures decoding at once: zero picks a default from GOMAXPROCS, one decodes them in turn.
func (d *Decoder) FrameThreads(n int) { d.frameThreads = n }

func (d *Decoder) frameCount() int {
	if d.frameThreads > 0 {
		return d.frameThreads
	}

	n := runtime.GOMAXPROCS(0)

	f := 1
	for f*f < n {
		f++
	}

	return min(f, 8)
}

type frameWorker struct {
	ctu  *ctuDecoder
	pic  *Picture
	last chan struct{}
	done chan struct{}
	err  error
	held []*Picture
}

func (d *Decoder) frameThreaded() bool { return d.frameCount() > 1 }

func (d *Decoder) startWorker() {
	w := &frameWorker{
		ctu:  d.ctu,
		pic:  d.cur,
		done: make(chan struct{}),
	}

	d.cur.acquire()
	d.ctu.waitRefs = true
	d.ctu.startFilter()
	d.work = w
	d.workers = append(d.workers, w)
}

func (d *Decoder) submitSlice(nal NALUnit, sh *sliceHeader, refs sliceRefs, missing bool) {
	w := d.work

	nal.RBSP = slices.Clone(nal.RBSP)
	nal.EPB = slices.Clone(nal.EPB)

	for l := range 2 {
		for _, r := range refs.refPics[l] {
			if r != nil {
				r.acquire()
				w.held = append(w.held, r)
			}
		}
	}

	prev, cur := w.last, make(chan struct{})
	w.last = cur

	go func() {
		defer close(cur)

		if prev != nil {
			<-prev
		}

		if missing {
			w.pic.Corrupt = true
		}

		w.ctu.sh = sh
		w.ctu.sliceRefs = refs

		if err := w.ctu.decodeSliceData(nal, sh); err != nil {
			w.pic.Corrupt = true
			w.err = errors.Join(w.err, err)
		}
	}()
}

func (w *frameWorker) finish(rows int) {
	if w.last != nil {
		<-w.last
	}

	if !w.ctu.complete() {
		w.pic.Corrupt = true
	}

	w.ctu.finishFilter()

	for _, r := range w.held {
		r.prog.waitDone()

		if r.Corrupt {
			w.pic.Corrupt = true
		}

		r.release()
	}

	w.pic.prog.finish(rows)
	w.pic.release()
	close(w.done)
}

func (d *Decoder) closeWorker() {
	if w := d.work; w != nil {
		go w.finish(int(w.ctu.s.picHeightInCtbs))
		d.work = nil
	}
}

func (d *Decoder) reap(wait bool) error {
	var err error

	if wait && len(d.workers) > 0 {
		<-d.workers[0].done
	}

	kept := d.workers[:0]

	for _, w := range d.workers {
		select {
		case <-w.done:
			err = errors.Join(err, w.err)
			d.freeCtu = append(d.freeCtu, w.ctu)
		default:
			kept = append(kept, w)
		}
	}

	clear(d.workers[len(kept):])
	d.workers = kept

	return err
}

func (d *Decoder) drainWorkers() error {
	d.closeWorker()

	var err error
	for len(d.workers) > 0 {
		err = errors.Join(err, d.reap(true))
	}

	return err
}

func (d *Decoder) deliver(pics []*Picture, err error) ([]*Picture, error) {
	for _, p := range pics {
		p.prog.waitDone()
	}

	if len(d.workers) > 0 {
		err = errors.Join(err, d.reap(false))
	}

	err = errors.Join(err, d.asyncErr, d.accelErr)
	d.asyncErr, d.accelErr = nil, nil

	return pics, err
}
