package stt

import (
	"encoding/binary"
	"math"
	"testing"
	"time"
)

// pcmTone is a 300 Hz tone at amp (0..1 of full scale); amp 0 is digital silence.
func pcmTone(d time.Duration, amp float64) []byte {
	n := int(d.Seconds() * segRate)
	b := make([]byte, 2*n)
	for i := range n {
		v := amp * 32767 * math.Sin(2*math.Pi*300*float64(i)/segRate)
		binary.LittleEndian.PutUint16(b[2*i:], uint16(int16(v)))
	}
	return b
}

func mix(parts ...[]byte) []byte {
	var out []byte
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

func segmentAll(s *Segmenter, pcm []byte, chunk int) []Segment {
	var segs []Segment
	for off := 0; off < len(pcm); off += chunk {
		segs = append(segs, s.Push(pcm[off:min(off+chunk, len(pcm))])...)
	}
	if seg, ok := s.Flush(); ok {
		segs = append(segs, seg)
	}
	return segs
}

const sec = time.Second

func TestSegmenterSilenceSendsNothing(t *testing.T) {
	if segs := segmentAll(&Segmenter{}, pcmTone(10*sec, 0), 3200); len(segs) != 0 {
		t.Fatalf("silence produced %d segments", len(segs))
	}
	// Very quiet hiss (below -55 dBFS) is silence too.
	if segs := segmentAll(&Segmenter{}, pcmTone(10*sec, 0.0005), 3200); len(segs) != 0 {
		t.Fatalf("hiss produced %d segments", len(segs))
	}
}

func TestSegmenterCutsAtPauses(t *testing.T) {
	speech := 0.3
	pcm := mix(pcmTone(sec, 0), pcmTone(2*sec, speech), pcmTone(sec, 0), pcmTone(3*sec, speech), pcmTone(sec, 0))
	segs := segmentAll(&Segmenter{}, pcm, 3200)
	if len(segs) != 2 {
		t.Fatalf("got %d segments: %+v", len(segs), segs)
	}
	for i, s := range segs {
		if s.Reason != "pause" {
			t.Errorf("segment %d reason %q", i, s.Reason)
		}
		if got, want := len(s.PCM), int((s.End-s.Start).Seconds()*bytesPerSec); got != want {
			t.Errorf("segment %d: %d bytes for %s", i, got, s.End-s.Start)
		}
	}
	// Each burst lies inside its segment, with a little pre-roll.
	if segs[0].Start > 1*sec-100*time.Millisecond || segs[0].Start < 1*sec-400*time.Millisecond || segs[0].End < 3*sec {
		t.Errorf("segment 0 = %s..%s, burst is 1s..3s", segs[0].Start, segs[0].End)
	}
	if segs[1].Start > 4*sec || segs[1].End < 7*sec || segs[1].Start < segs[0].End {
		t.Errorf("segment 1 = %s..%s, burst is 4s..7s (seg 0 ends %s)", segs[1].Start, segs[1].End, segs[0].End)
	}
}

// Non-stop sound: forced cut at MaxLen, at the quietest point of the lookback,
// and the rest is carried over (contiguous: nothing lost, nothing repeated).
func TestSegmenterMaxLenCutsAtQuietestPoint(t *testing.T) {
	pcm := mix(pcmTone(12*sec, 0.3), pcmTone(150*time.Millisecond, 0.03), pcmTone(8*sec, 0.3))
	segs := segmentAll(&Segmenter{MaxLen: 15 * sec}, pcm, 3200)
	if len(segs) != 2 {
		t.Fatalf("got %d segments", len(segs))
	}
	if segs[0].Reason != "max" {
		t.Fatalf("reason %q", segs[0].Reason)
	}
	if d := segs[0].End - 12075*time.Millisecond; d < -100*time.Millisecond || d > 100*time.Millisecond {
		t.Fatalf("cut at %s, want ≈12.07s (the dip)", segs[0].End)
	}
	if segs[1].Start != segs[0].End {
		t.Fatalf("not contiguous: %s then %s", segs[0].End, segs[1].Start)
	}
	total := len(segs[0].PCM) + len(segs[1].PCM)
	if total < len(pcm)-frameBytes {
		t.Fatalf("lost audio: %d of %d bytes", total, len(pcm))
	}
}

// Speech over steady background music: once the floor has adapted to the music,
// the speech stands out and the line ends at the speaker's pause.
func TestSegmenterSpeechOverMusic(t *testing.T) {
	music := 0.05 // ≈ -29 dBFS
	pcm := mix(pcmTone(40*sec, music), pcmTone(3*sec, 0.3), pcmTone(3*sec, music))
	segs := segmentAll(&Segmenter{}, pcm, 3200)
	last := segs[len(segs)-1]
	if last.Reason != "pause" || last.Start > 40*sec || last.End < 43*sec || last.End > 44*sec {
		t.Fatalf("speech segment = %+v (want pause-ended, covering 40s..43s)", Segment{Start: last.Start, End: last.End, Reason: last.Reason})
	}
	// Music before it may be sent while the floor adapts, but never overlapping.
	for i := 1; i < len(segs); i++ {
		if segs[i].Start < segs[i-1].End {
			t.Fatalf("overlap at %d", i)
		}
	}
}

func TestSegmenterFlushAndChunking(t *testing.T) {
	pcm := mix(pcmTone(500*time.Millisecond, 0), pcmTone(2*sec, 0.3))
	a := segmentAll(&Segmenter{}, pcm, 3200)
	b := segmentAll(&Segmenter{}, pcm, 999) // odd sizes: partial frames carried
	if len(a) != 1 || a[0].Reason != "flush" {
		t.Fatalf("got %+v", a)
	}
	if len(b) != 1 || len(b[0].PCM) != len(a[0].PCM) || b[0].Start != a[0].Start {
		t.Fatalf("chunking changed the result: %d/%s vs %d/%s", len(b[0].PCM), b[0].Start, len(a[0].PCM), a[0].Start)
	}
	// A blip shorter than MinVoiced is not worth a request.
	if segs := segmentAll(&Segmenter{}, mix(pcmTone(sec, 0), pcmTone(100*time.Millisecond, 0.3), pcmTone(sec, 0)), 3200); len(segs) != 0 {
		t.Fatalf("blip produced %+v", segs)
	}
}
