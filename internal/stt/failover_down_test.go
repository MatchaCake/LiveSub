package stt

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestMarkDownSwitchesAtOnceAndProbesRarely(t *testing.T) {
	f := NewFailover(FailoverPolicy{ProbeInterval: time.Minute})
	if f.ShouldUseBackup() {
		t.Fatal("backup before any failure")
	}
	f.GoogleFailed()
	if f.ShouldUseBackup() {
		t.Fatal("one ordinary failure switched")
	}
	f.MarkDown(DownBalance)
	if !f.ShouldUseBackup() {
		t.Fatal("no balance did not switch at once")
	}
	if got := f.ProbeInterval(); got != 10*time.Minute {
		t.Fatalf("probe interval while out of balance = %s", got)
	}
	f.EnterBackup()
	if !f.ProbeResult(true) {
		t.Fatal("one good probe after a balance refusal should recover")
	}
	if f.Down() != DownNone || f.Failures() != 0 || f.ProbeInterval() != time.Minute {
		t.Fatal("recovery did not clear the down state")
	}
	// Key refused: switch at once, but recover only after RecoverAfter probes.
	f.MarkDown(DownAuth)
	if !f.ShouldUseBackup() || f.ProbeInterval() != time.Minute {
		t.Fatal("auth refusal")
	}
	if f.ProbeResult(true) || !f.ProbeResult(true) {
		t.Fatal("auth refusal should need 2 good probes")
	}
	// A working stream clears it too.
	f.MarkDown(DownBalance)
	f.GoogleHealthy()
	if f.ShouldUseBackup() || f.Down() != DownNone {
		t.Fatal("healthy stream did not clear MarkDown")
	}
	// Backup cooling down: even a refusal does not send streams to it.
	f.BackupFailed()
	f.MarkDown(DownBalance)
	if f.ShouldUseBackup() {
		t.Fatal("switched to a backup that is cooling down")
	}
}

func TestIsNoBalance(t *testing.T) {
	if !IsNoBalance(fmt.Errorf("%w: %w: x", ErrDeepSeekAuth, ErrDeepSeekNoBalance)) {
		t.Fatal("stream error")
	}
	if !IsNoBalance(&deepSeekError{Status: 402}) || IsNoBalance(&deepSeekError{Status: 401}) || IsNoBalance(nil) || IsNoBalance(errors.New("402")) {
		t.Fatal("request error")
	}
}

func TestGetDeepSeekBalance(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer k" {
			w.WriteHeader(401)
			_, _ = io.WriteString(w, `{"error":{"message":"Authentication Fails"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"is_available":true,"balance_infos":[{"currency":"CNY","total_balance":"49.90","granted_balance":"0.00","topped_up_balance":"49.90"}]}`)
	}))
	defer srv.Close()
	b, err := GetDeepSeekBalance(context.Background(), nil, srv.URL, "k")
	if err != nil || !b.Available || b.Total["CNY"] != 49.90 {
		t.Fatalf("balance = %+v, %v", b, err)
	}
	_, err = GetDeepSeekBalance(context.Background(), nil, srv.URL, "bad")
	var de *deepSeekError
	if !errors.As(err, &de) || de.Status != 401 {
		t.Fatalf("err = %v", err)
	}
	if got := err.Error(); len(got) == 0 || contains(got, "bad") {
		t.Fatalf("error leaks the key: %q", got)
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

// The next probe is counted from the last one, not from a pipeline restart;
// a recognizer that fails again soon after recovering is probed less often.
func TestProbeTimingSurvivesRestartAndBacksOffFlaps(t *testing.T) {
	now := time.Unix(1000, 0)
	f := NewFailover(FailoverPolicy{ProbeInterval: time.Minute})
	f.now = func() time.Time { return now }
	f.GoogleFailed()
	if !f.EnterBackup() {
		t.Fatal("first entry not fresh")
	}
	now = now.Add(40 * time.Second) // pipeline restarts here
	if f.EnterBackup() {
		t.Fatal("re-entry after restart counted as a new outage")
	}
	if got := f.NextProbeIn(); got != 20*time.Second {
		t.Fatalf("next probe in %s, want 20s", got)
	}
	f.ProbeResult(true)
	f.ProbeResult(true) // recovered
	now = now.Add(time.Minute)
	f.GoogleFailed()
	f.EnterBackup() // fails again within 5 min: a flap
	if got := f.ProbeInterval(); got != 2*time.Minute {
		t.Fatalf("interval after a flap = %s", got)
	}
	f.Reset()
	if f.Failures() != 0 || f.ShouldUseBackup() {
		t.Fatal("Reset")
	}
}
