package agent

import (
	"context"
	"io"
	"sync"
)

// audioPump is the only reader of the pipeline's audio. Recognizer streams
// (Google, backup) each get a streamReader view, closed when the stream ends.
//
// Why: every recognizer stream reads audio in its own goroutine, and that
// goroutine can outlive the stream while it is blocked in Read — for example
// while all outputs are paused (pausableReader blocks) and the backup server
// ends idle streams every 60 s. With the shared reader read directly, those
// stale goroutines piled up and, on resume, each grabbed a chunk of audio meant
// for the live stream. A closed view returns io.EOF at once instead.
type audioPump struct {
	ch  chan []byte
	err error // set before ch is closed
}

// newAudioPump starts reading r in 100 ms chunks until it fails or ctx ends.
// The 2 s buffer is about what the ffmpeg pipe held before: a longer backlog
// would only make subtitles lag after a reconnect.
func newAudioPump(ctx context.Context, r io.Reader) *audioPump {
	p := &audioPump{ch: make(chan []byte, 20)}
	go func() {
		defer close(p.ch)
		for ctx.Err() == nil {
			buf := make([]byte, 3200)
			n, err := r.Read(buf)
			if n > 0 {
				select {
				case p.ch <- buf[:n]:
				case <-ctx.Done():
					p.err = io.EOF
					return
				}
			}
			if err != nil {
				p.err = err
				return
			}
		}
		p.err = io.EOF
	}()
	return p
}

// reader returns a view for one stream; call close when the stream is done.
func (p *audioPump) reader() *streamReader {
	return &streamReader{p: p, done: make(chan struct{})}
}

type streamReader struct {
	p    *audioPump
	done chan struct{}
	once sync.Once
	rest []byte // part of a chunk not yet returned
}

// close ends the view (safe to call more than once, from any goroutine).
func (s *streamReader) close() { s.once.Do(func() { close(s.done) }) }

func (s *streamReader) Read(b []byte) (int, error) {
	if len(s.rest) == 0 {
		select {
		case <-s.done:
			return 0, io.EOF // stream over: never take audio meant for the next one
		default:
		}
		select {
		case chunk, ok := <-s.p.ch:
			if !ok {
				return 0, s.p.err
			}
			s.rest = chunk
		case <-s.done:
			return 0, io.EOF
		}
	}
	n := copy(b, s.rest)
	s.rest = s.rest[n:]
	return n, nil
}
