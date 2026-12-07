package sim

import (
	"math"
	"strings"
	"testing"

	"github.com/rudisstein/shop-sim/internal/emit"
)

const spoolMaxBytes = 21474836480

// TestSpoolAndQueueDescribeOneDisk pins the two views of the filesystem against
// each other. A queue that claims more bytes than the disk holds, or a spool that
// disagrees with the free-space gauge, is the kind of contradiction that makes an
// SRE stop trusting the data in the middle of a disk-full incident.
func TestSpoolAndQueueDescribeOneDisk(t *testing.T) {
	for _, variant := range []string{"leak-to-field", "bounce-storm", "clean-run"} {
		rec, _ := runScenario(t, runConfig{variant: variant})

		byTime := map[int64]map[string]emit.Metric{}
		for _, m := range rec.metrics {
			switch m.Name {
			case "postfix.qmgr.spool_used_bytes", "postfix.qmgr.queue_bytes":
				k := m.Time.UnixNano()
				if byTime[k] == nil {
					byTime[k] = map[string]emit.Metric{}
				}
				byTime[k][m.Name] = m
			case "node_filesystem_avail_bytes":
				// The spool is one of several mountpoints; the others have room.
				if m.Attrs["mountpoint"] != "/var/spool" {
					continue
				}
				k := m.Time.UnixNano()
				if byTime[k] == nil {
					byTime[k] = map[string]emit.Metric{}
				}
				byTime[k][m.Name] = m
			}
		}
		if len(byTime) < 10 {
			t.Fatalf("%s: only %d samples, the test proves nothing", variant, len(byTime))
		}
		for _, set := range byTime {
			spool, ok1 := set["postfix.qmgr.spool_used_bytes"]
			queue, ok2 := set["postfix.qmgr.queue_bytes"]
			avail, ok3 := set["node_filesystem_avail_bytes"]
			if !ok1 || !ok2 || !ok3 {
				continue
			}
			if queue.Value > spool.Value {
				t.Fatalf("%s: queue_bytes %.0f exceeds the spool %.0f it lives on",
					variant, queue.Value, spool.Value)
			}
			if spool.Value > spoolMaxBytes {
				t.Fatalf("%s: spool_used %.0f exceeds the filesystem %.0f",
					variant, spool.Value, float64(spoolMaxBytes))
			}
			if spool.Value+avail.Value > spoolMaxBytes {
				t.Fatalf("%s: spool %.0f + avail %.0f > the filesystem %.0f",
					variant, spool.Value, avail.Value, float64(spoolMaxBytes))
			}
		}
	}
}

// TestQueueBytesPriceTheQueue is the arithmetic the investigator will redo: bytes
// divided by queued messages has to give the message size back, so the two series
// are one fact expressed twice rather than two conflicting facts.
func TestQueueBytesPriceTheQueue(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})

	total := findSeries(rec, "postfix.qmgr.messages", nil)
	queue := findSeries(rec, "postfix.qmgr.queue_bytes", nil)
	if len(total) == 0 || len(queue) != len(total) {
		t.Fatal("the queue series are not aligned")
	}
	spool := findSeries(rec, "postfix.qmgr.spool_used_bytes", nil)
	checked := 0
	for i := range queue {
		msgs := total[i].Value
		if msgs < 100 {
			continue
		}
		// While the restart rewrites the queue the footprint follows the spool,
		// not the messages: the files were moved, not shrunk. Those samples are
		// the false hope and are not arithmetic evidence either way.
		if spool[i].Value == queue[i].Value {
			continue
		}
		implied := queue[i].Value / msgs
		if implied < 3250586*0.9 || implied > 3250586*1.1 {
			t.Fatalf("queue_bytes prices %.0f messages at %.0f bytes each", msgs, implied)
		}
		checked++
	}
	if checked == 0 {
		t.Fatal("no sample with a populated queue")
	}
}

// TestRestartDipIsNotARoundFraction is about how the relief *reads*. The dip is
// the false hope: the filesystem reports room while every message is still
// queued. A value that lands on a round fraction of the disk (0.6 x capacity,
// to the byte) looks like a clamp or an overflow rather than a measurement, and
// a reader is right to distrust a capacity number that moves in round steps.
func TestRestartDipIsNotARoundFraction(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})

	spool := findSeries(rec, "postfix.qmgr.spool_used_bytes", nil)
	if len(spool) < 10 {
		t.Fatal("no spool series")
	}
	dipped := false
	for i := 1; i < len(spool); i++ {
		if spool[i].Value >= spool[i-1].Value {
			continue
		}
		dipped = true
		share := spool[i].Value / float64(spoolMaxBytes)
		// A round tenth of the disk is what a hand-written fraction looks like.
		if math.Abs(share*10-math.Round(share*10)) < 1e-9 {
			t.Fatalf("the relief lands on %.3f of the disk (%.0f bytes): a round fraction reads "+
				"like a clamp", share, spool[i].Value)
		}
		if share < 0.3 || share > 0.8 {
			t.Fatalf("the relief leaves the disk at %.0f%%, which no longer reads as a dip",
				share*100)
		}
	}
	if !dipped {
		t.Fatal("the restart produced no relief at all")
	}
}

// TestENOSPCLinesNameTheFilesystemTheyFailedOn is the join between the two
// signals. Postfix logs the path it could not write, and the filesystem gauge is
// labelled by mountpoint; if the log names no path, a reader has to guess which
// of the host's filesystems is full - and the one that fills is not the one with
// the most free space.
func TestENOSPCLinesNameTheFilesystemTheyFailedOn(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})

	mounts := map[string]bool{}
	for _, m := range rec.metrics {
		if m.Name == "node_filesystem_avail_bytes" {
			mounts[m.Attrs["mountpoint"]] = true
		}
	}
	if len(mounts) < 2 {
		t.Fatalf("only %d filesystems reported: %v", len(mounts), mounts)
	}

	checked := 0
	for _, l := range rec.logs {
		if !strings.Contains(l.Body, "No space left on device") {
			continue
		}
		path, ok := attrOf(l, "filesystem.path")
		if !ok {
			t.Fatalf("ENOSPC line names no path: %q", l.Body)
		}
		p, _ := path.(string)
		if !strings.Contains(l.Body, p) {
			t.Fatalf("the path attribute (%q) is not in the line: %q", p, l.Body)
		}
		// The path has to resolve to one of the reported mountpoints, or the join
		// is guesswork.
		matched := false
		for mnt := range mounts {
			if strings.HasPrefix(p, mnt) {
				matched = true
			}
		}
		if !matched {
			t.Fatalf("path %q belongs to none of the reported mountpoints %v", p, mounts)
		}
		checked++
	}
	if checked == 0 {
		t.Fatal("no ENOSPC line in the capture")
	}
}
