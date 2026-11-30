package stt

import (
	"testing"
	"time"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time          { return c.t }
func (c *clock) add(d time.Duration)     { c.t = c.t.Add(d) }
func newTestFailover(c *clock) *Failover { f := NewFailover(FailoverPolicy{}); f.now = c.now; return f }

func TestFailoverThreshold(t *testing.T) {
	c := &clock{t: time.Unix(1000, 0)}
	f := newTestFailover(c)
	if f.ShouldUseBackup() {
		t.Fatal("healthy Google must not switch")
	}
	f.GoogleFailed()
	f.GoogleFailed()
	if f.ShouldUseBackup() {
		t.Fatal("2 quick failures must not switch (threshold 3)")
	}
	f.GoogleFailed()
	if f.ShouldUseBackup() {
		t.Fatal("3 failures within a second (a burst of fast errors) must not switch yet")
	}
	c.add(20 * time.Second)
	f.GoogleFailed()
	if !f.ShouldUseBackup() {
		t.Fatal("consecutive failures lasting 20 s must switch")
	}
}

func TestFailoverHealthyResets(t *testing.T) {
	c := &clock{t: time.Unix(1000, 0)}
	f := newTestFailover(c)
	f.GoogleFailed()
	f.GoogleFailed()
	f.GoogleHealthy() // e.g. a normal 305 s rotation in between
	f.GoogleFailed()
	if f.ShouldUseBackup() {
		t.Fatal("failures separated by a healthy stream are not consecutive")
	}
}

func TestFailoverWindow(t *testing.T) {
	c := &clock{t: time.Unix(1000, 0)}
	f := newTestFailover(c)
	f.GoogleFailed()
	c.add(30 * time.Second)
	if f.ShouldUseBackup() {
		t.Fatal("one failure is never enough")
	}
	f.GoogleFailed()
	if f.ShouldUseBackup() {
		t.Fatal("2 failures within 30 s: below the 60 s window")
	}
	c.add(31 * time.Second)
	if !f.ShouldUseBackup() {
		t.Fatal("Google failing for > 60 s (2 failures, slow ones) must switch")
	}
}

func TestFailoverBackupCooldownAndRecovery(t *testing.T) {
	c := &clock{t: time.Unix(1000, 0)}
	f := newTestFailover(c)
	for range 3 {
		f.GoogleFailed()
		c.add(10 * time.Second)
	}
	f.EnterBackup()
	f.BackupFailed()
	if f.ShouldUseBackup() {
		t.Fatal("backup just failed: must not be retried during its cooldown")
	}
	c.add(2*time.Minute + time.Second)
	if !f.ShouldUseBackup() {
		t.Fatal("after the cooldown, a still-failing Google goes back to the backup")
	}
	f.EnterBackup()
	if f.ProbeResult(true) {
		t.Fatal("one good probe is not enough (recover_after 2)")
	}
	f.ProbeResult(false)
	if f.ProbeResult(true) {
		t.Fatal("probes must be consecutive")
	}
	if !f.ProbeResult(true) {
		t.Fatal("2 good probes in a row: recovered")
	}
	if f.Failures() != 0 || f.ShouldUseBackup() {
		t.Fatal("recovery clears the failure run")
	}
}
