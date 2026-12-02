package stt

import (
	"encoding/binary"
	"math"
	"time"
)

// Segmenter cuts a live 16 kHz s16le mono stream into utterance-sized pieces
// for recognizers that only take whole files (DeepSeek ASR: one upload, one
// transcript, no streaming, no timestamps).
//
// Pieces are contiguous: every byte of audio goes into exactly one segment (or
// is dropped as silence), so as long as cuts fall in pauses no word is lost or
// repeated. Overlapping windows would need the transcripts to be merged, which
// is unreliable without word timestamps.
//
// A segment ends
//   - at a pause: QuietFor of quiet audio after at least MinVoiced of voiced
//     audio (normal case; ends the subtitle line where the speaker paused);
//   - at MaxLen: cut at the quietest 100 ms of the last Lookback, the rest is
//     carried into the next segment (singing, talking over music);
//   - by Flush (audio stopped: paused outputs, stream end).
//
// "Voiced" is a frame at least VoicedDB above a noise floor that tracks the
// minimum frame energy and rises slowly (FloorRiseDB per second), so steady
// background music lifts the floor and speech on top of it still stands out.
// Audio that never had MinVoiced voiced frames is not sent (it would only cost
// money and invite hallucinated text); up to PreRoll of it is kept in front of
// the next voiced audio so soft word onsets are not cut off.
type Segmenter struct {
	MaxLen      time.Duration // hard cap on a segment (default 15 s; DeepSeek allows 120 s)
	QuietFor    time.Duration // pause that ends a segment (default 500 ms)
	MinVoiced   time.Duration // voiced audio a segment needs to be sent (default 300 ms)
	Lookback    time.Duration // where a forced cut may fall, before MaxLen (default 3 s)
	PreRoll     time.Duration // quiet audio kept before voice starts (default 300 ms)
	VoicedDB    float64       // voiced = this many dB above the floor (default 8)
	FloorRiseDB float64       // floor rise, dB per second (default 1)
	SilenceDBFS float64       // frames below this are never voiced (default -55)

	init    bool
	pos     time.Duration // stream time of buf[0]
	buf     []byte        // current segment audio (whole frames)
	energy  []float64     // dBFS per frame of buf
	voiced  int           // voiced frames in buf
	quiet   int           // trailing quiet frames in buf
	partial []byte        // < 1 frame not yet analysed
	floor   float64
}

// Segment is one piece of audio to recognize.
type Segment struct {
	PCM        []byte
	Start, End time.Duration // stream time
	Reason     string        // "pause" | "max" | "flush"
}

const (
	segRate       = 16000
	frameBytes    = 640 // 20 ms
	frameDur      = 20 * time.Millisecond
	bytesPerSec   = segRate * 2
	cutWindowFrms = 5 // 100 ms window for the quietest-point search
)

func (s *Segmenter) defaults() {
	if s.init {
		return
	}
	s.init = true
	if s.MaxLen <= 0 {
		s.MaxLen = 15 * time.Second
	}
	if s.MaxLen > 110*time.Second { // DeepSeek accepts at most 120 s per file
		s.MaxLen = 110 * time.Second
	}
	if s.QuietFor <= 0 {
		s.QuietFor = 500 * time.Millisecond
	}
	if s.MinVoiced <= 0 {
		s.MinVoiced = 300 * time.Millisecond
	}
	if s.Lookback <= 0 {
		s.Lookback = 3 * time.Second
	}
	if s.Lookback > s.MaxLen/2 {
		s.Lookback = s.MaxLen / 2
	}
	if s.PreRoll <= 0 {
		s.PreRoll = 300 * time.Millisecond
	}
	if s.VoicedDB <= 0 {
		s.VoicedDB = 8
	}
	if s.FloorRiseDB <= 0 {
		s.FloorRiseDB = 1
	}
	if s.SilenceDBFS == 0 {
		s.SilenceDBFS = -55
	}
	s.floor = s.SilenceDBFS
}

func frames(d time.Duration) int { return int(d / frameDur) }

func durOf(nbytes int) time.Duration {
	return time.Duration(nbytes) * time.Second / bytesPerSec
}

func frameDBFS(f []byte) float64 {
	var sum float64
	n := len(f) / 2
	for i := 0; i < n; i++ {
		v := float64(int16(binary.LittleEndian.Uint16(f[2*i:])))
		sum += v * v
	}
	rms := math.Sqrt(sum/float64(n)) / 32768
	if rms < 1e-6 {
		return -120
	}
	return 20 * math.Log10(rms)
}

// Push adds audio and returns the segments it completed (usually none).
func (s *Segmenter) Push(pcm []byte) []Segment {
	s.defaults()
	var out []Segment
	data := pcm
	if len(s.partial) > 0 {
		data = append(s.partial, pcm...)
		s.partial = nil
	}
	for len(data) >= frameBytes {
		f := data[:frameBytes]
		data = data[frameBytes:]
		if seg, ok := s.addFrame(f); ok {
			out = append(out, seg)
		}
	}
	if len(data) > 0 {
		s.partial = append([]byte(nil), data...)
	}
	return out
}

func (s *Segmenter) addFrame(f []byte) (Segment, bool) {
	e := frameDBFS(f)
	// Noise floor: follows the energy down at once, rises slowly.
	if e < s.floor {
		s.floor = e
	} else {
		s.floor = math.Min(e, s.floor+s.FloorRiseDB*frameDur.Seconds())
	}
	if s.floor < s.SilenceDBFS-30 {
		s.floor = s.SilenceDBFS - 30
	}
	isVoiced := e >= s.SilenceDBFS && e >= s.floor+s.VoicedDB

	s.buf = append(s.buf, f...)
	s.energy = append(s.energy, e)
	if isVoiced {
		s.voiced++
		s.quiet = 0
	} else {
		s.quiet++
	}

	if s.voiced < frames(s.MinVoiced) {
		// Nothing worth sending yet. If voice never really started, drop old
		// quiet audio but keep PreRoll (and any voiced frames' context).
		if s.voiced == 0 && len(s.energy) > frames(s.PreRoll) {
			s.drop(len(s.energy) - frames(s.PreRoll))
		} else if len(s.energy) >= frames(s.MaxLen) {
			// A few voiced blips spread over MaxLen: noise, not speech.
			s.drop(len(s.energy) - frames(s.PreRoll))
			s.recount()
		}
		return Segment{}, false
	}
	if s.quiet >= frames(s.QuietFor) {
		return s.cut(len(s.energy), "pause"), true
	}
	if len(s.energy) >= frames(s.MaxLen) {
		return s.cut(s.quietestCut(), "max"), true
	}
	return Segment{}, false
}

// quietestCut returns the frame index to cut at: the middle of the quietest
// 100 ms window within the last Lookback.
func (s *Segmenter) quietestCut() int {
	n := len(s.energy)
	lo := n - frames(s.Lookback)
	if lo < 1 {
		lo = 1
	}
	best, bestAt := math.Inf(1), n
	for i := lo; i+cutWindowFrms <= n; i++ {
		var sum float64
		for _, x := range s.energy[i : i+cutWindowFrms] {
			sum += x
		}
		if sum < best {
			best, bestAt = sum, i+cutWindowFrms/2
		}
	}
	return bestAt
}

// cut emits frames [0, at) as a segment and keeps the rest.
func (s *Segmenter) cut(at int, reason string) Segment {
	nb := at * frameBytes
	seg := Segment{
		PCM:    append([]byte(nil), s.buf[:nb]...),
		Start:  s.pos,
		End:    s.pos + durOf(nb),
		Reason: reason,
	}
	s.drop(at)
	s.recount()
	return seg
}

// drop discards the first n frames of the current segment.
func (s *Segmenter) drop(n int) {
	s.pos += durOf(n * frameBytes)
	s.buf = append(s.buf[:0], s.buf[n*frameBytes:]...)
	s.energy = append(s.energy[:0], s.energy[n:]...)
}

// recount recomputes voiced/quiet for the frames carried over after a cut.
// Floor-relative voicing is re-judged against the current floor.
func (s *Segmenter) recount() {
	s.voiced, s.quiet = 0, 0
	for _, e := range s.energy {
		if e >= s.SilenceDBFS && e >= s.floor+s.VoicedDB {
			s.voiced++
			s.quiet = 0
		} else {
			s.quiet++
		}
	}
}

// Flush returns what is buffered as a final segment if it holds enough voiced
// audio, and resets. Call when the audio stops (pause, stream end).
func (s *Segmenter) Flush() (Segment, bool) {
	s.defaults()
	s.partial = nil
	if s.voiced < frames(s.MinVoiced) || len(s.energy) == 0 {
		s.drop(len(s.energy))
		s.voiced, s.quiet = 0, 0
		return Segment{}, false
	}
	return s.cut(len(s.energy), "flush"), true
}

// Pending is the audio currently buffered (not yet emitted or dropped).
func (s *Segmenter) Pending() time.Duration { return durOf(len(s.buf)) }
