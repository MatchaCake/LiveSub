package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"strconv"
	"time"

	stream "github.com/MatchaCake/bilibili_stream_lib"
	"github.com/christian-lee/livesub/internal/streamurl"
)

// streamTest: `livesub stream-test [--skip-legacy] [--seconds N] <room_id>` —
// the pipeline's first two steps only: get the stream URL exactly as a live
// room would (anonymous steps; the account step needs the running service) and
// read N seconds of audio with the same ffmpeg capture. No recognition, no
// translation, no danmaku. Prints every step tried.
func streamTest(args []string) error {
	fs := flag.NewFlagSet("stream-test", flag.ContinueOnError)
	skip := fs.Bool("skip-legacy", false, "start at the v2 request (test the fallback on a normal room)")
	secs := fs.Int("seconds", 5, "seconds of audio to read")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("usage: livesub stream-test [--skip-legacy] [--seconds N] <room_id>")
	}
	room, err := strconv.ParseInt(fs.Arg(0), 10, 64)
	if err != nil {
		return fmt.Errorf("room id: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(*secs)*time.Second+90*time.Second)
	defer cancel()

	if real, err := stream.ResolveRoomID(ctx, room); err == nil && real != 0 {
		room = real
	}
	r := streamurl.New()
	r.SkipLegacy = *skip
	t0 := time.Now()
	res, err := r.Resolve(ctx, room, nil)
	if err != nil {
		if e, ok := err.(*streamurl.Error); ok {
			for _, a := range e.Attempts {
				fmt.Println("  failed:", a)
			}
			fmt.Println("reason:", e.Reason())
		}
		return err
	}
	for _, a := range res.Attempts {
		fmt.Println("  failed:", a)
	}
	fmt.Printf("stream URL via %s (%s/%s) in %v\n", res.Step, res.Format, res.Codec, time.Since(t0).Round(time.Millisecond))

	t1 := time.Now()
	audio, err := stream.CaptureAudio(ctx, res.URL, nil)
	if err != nil {
		return err
	}
	want := int64(*secs) * 32000 // 16 kHz, 16-bit, mono
	n, err := io.CopyN(io.Discard, audio, want)
	audio.Close()
	fmt.Printf("audio: %d bytes = %.1f s in %v\n", n, float64(n)/32000, time.Since(t1).Round(time.Millisecond))
	if n < want {
		return fmt.Errorf("audio ended early: %v", err)
	}
	return nil
}
