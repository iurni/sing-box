// SPDX-License-Identifier: PolyForm-Noncommercial-1.0.0

package stream

import (
	"bytes"
	"errors"
	"os"
	"testing"
	"time"
)

func TestReadTallyIntoScratchAndDuplicateFrames(t *testing.T) {
	t1 := tally{
		largest: 50,
		settled: 40,
		next:    45,
		stripes: []heldStripe{
			{first: 40, whole: true},
			{first: 45, packets: 3, repairs: 1},
		},
	}
	t2 := tally{
		largest: 90,
		settled: 80,
		next:    88,
		more:    true,
		stripes: []heldStripe{
			{first: 80, packets: 5, repairs: 2},
		},
	}

	// Build a packet with TWO fTally frames in its report section.
	var rep []byte
	rep = appendTally(rep, &t1)
	rep = appendTally(rep, &t2)
	pkt := reportPart(nil, rep)

	var scratch tally
	var room [inlineFrames]frame
	pn, _, frames, err := parsePacketInto(pkt, room[:], &scratch)
	if err != nil {
		t.Fatalf("parsePacketInto: %v", err)
	}
	if pn != 0 || len(frames) != 2 {
		t.Fatalf("pn=%d len(frames)=%d, want 0, 2", pn, len(frames))
	}
	if frames[0].tally == frames[1].tally {
		t.Fatal("second fTally aliased first fTally's scratch pointer")
	}
	if frames[0].tally.largest != 50 || len(frames[0].tally.stripes) != 2 {
		t.Fatalf("first tally clobbered: %+v", frames[0].tally)
	}
	if frames[1].tally.largest != 90 || len(frames[1].tally.stripes) != 1 || !frames[1].tally.more {
		t.Fatalf("second tally mismatch: %+v", frames[1].tally)
	}

	// Single-tally steady state must reuse scratch with 0 allocs.
	rep1 := appendTally(nil, &t1)
	pkt1 := reportPart(nil, rep1)
	_, _, _, _ = parsePacketInto(pkt1, room[:], &scratch)
	allocs := testing.AllocsPerRun(200, func() {
		_, _, fs, err := parsePacketInto(pkt1, room[:], &scratch)
		if err != nil || len(fs) != 1 || fs[0].tally.largest != 50 {
			t.Fatalf("parsePacketInto failed: %v", err)
		}
	})
	if allocs > 0 {
		t.Fatalf("parsePacketInto with scratch tally allocs = %.1f, want 0", allocs)
	}
}

func TestStreamReadDeadlineReuseAndImmediateExpiry(t *testing.T) {
	c := New(Config{
		Client: true,
		Send:   func(uint8, []byte, bool) error { return nil },
	})
	defer c.Drop()

	s, err := c.Open("127.0.0.1:80")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	// Set a future deadline, then reset it, then expire it immediately.
	if err := s.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("SetReadDeadline 1: %v", err)
	}
	s.mu.Lock()
	firstTimer := s.deadlineTimer
	s.mu.Unlock()
	if firstTimer == nil {
		t.Fatal("expected deadlineTimer created")
	}

	if err := s.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatalf("SetReadDeadline 2: %v", err)
	}
	s.mu.Lock()
	secondTimer := s.deadlineTimer
	s.mu.Unlock()
	if secondTimer != firstTimer {
		t.Fatal("expected deadlineTimer to be reused via Reset")
	}

	readErr := make(chan error, 1)
	go func() {
		var b [16]byte
		_, err := s.Read(b[:])
		readErr <- err
	}()
	time.Sleep(15 * time.Millisecond)

	// Past deadline must wake blocked Read immediately.
	if err := s.SetReadDeadline(time.Now().Add(-time.Second)); err != nil {
		t.Fatalf("SetReadDeadline past: %v", err)
	}
	select {
	case err := <-readErr:
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("Read err = %v, want ErrDeadlineExceeded", err)
		}
	case <-time.After(time.Second):
		t.Fatal("blocked Read did not wake on immediate deadline")
	}
}

func TestDatagramQueueCompaction(t *testing.T) {
	c := New(Config{
		Client: true,
		Send:   func(uint8, []byte, bool) error { return nil },
	})
	defer c.Drop()

	s, err := c.Open("udp:127.0.0.1:53")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	// Push/pop 500 datagrams with an ongoing backlog of 40 so both
	// half-compaction and empty-reset branches execute in order.
	for i := range 500 {
		pkt := []byte{byte(i >> 8), byte(i)}
		s.pushDatagram(pkt)
		if i >= 40 {
			want := []byte{byte((i - 40) >> 8), byte(i - 40)}
			got, err := s.ReadDatagram()
			if err != nil || !bytes.Equal(got, want) {
				t.Fatalf("ReadDatagram(%d) = %x, %v; want %x", i-40, got, err, want)
			}
		}
	}
	for i := 460; i < 500; i++ {
		want := []byte{byte(i >> 8), byte(i)}
		got, err := s.ReadDatagram()
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("drain ReadDatagram(%d) = %x, %v; want %x", i, got, err, want)
		}
	}
	s.mu.Lock()
	if s.dgInHead != 0 || len(s.dgIn) != 0 {
		t.Fatalf("dgIn not reset to 0 after drain: head=%d len=%d", s.dgInHead, len(s.dgIn))
	}
	s.mu.Unlock()
}

func TestSendDatagramFallbackNoDoubleCall(t *testing.T) {
	var singleCalls, batchCalls int
	c := New(Config{
		Client: true,
		Send:   func(uint8, []byte, bool) error { return nil },
		Datagram: func(uint64, []byte) bool {
			singleCalls++
			return false
		},
		Datagrams: func(uint64, [][]byte) bool {
			batchCalls++
			return false
		},
	})
	defer c.Drop()

	s, err := c.Open("udp:127.0.0.1:53")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	if err := s.SendDatagram([]byte("hello")); err != nil {
		t.Fatalf("SendDatagram: %v", err)
	}
	if singleCalls != 1 {
		t.Fatalf("Datagram callback called %d times, want 1", singleCalls)
	}
	if batchCalls != 0 {
		t.Fatalf("Datagrams callback called %d times on SendDatagram fallback, want 0", batchCalls)
	}

	// Oversized datagram must return ErrDatagramTooLarge directly.
	oversized := make([]byte, s.MaxDatagram()+1)
	if err := s.SendDatagram(oversized); !errors.Is(err, ErrDatagramTooLarge) {
		t.Fatalf("oversized SendDatagram err = %v, want ErrDatagramTooLarge", err)
	}
	if singleCalls != 2 || batchCalls != 0 {
		t.Fatalf("after oversized: singleCalls=%d batchCalls=%d, want 2, 0", singleCalls, batchCalls)
	}
}
