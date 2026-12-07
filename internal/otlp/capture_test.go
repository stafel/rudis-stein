package otlp

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rudisstein/shop-sim/internal/emit"
	"github.com/rudisstein/shop-sim/internal/model"
)

// TestCaptureWritesEverySignal checks the offline path the evaluation harness
// depends on: no collector, no network, one JSON line per record, and the same
// conversion a backend would see (cumulative histograms, resource attributes).
func TestCaptureWritesEverySignal(t *testing.T) {
	dir := t.TempDir()
	c, err := New(context.Background(), Config{
		CaptureDir: dir, Scenario: "newsletter-leak", Variant: "leak-to-field",
		Seed: 20241201,
	})
	if err != nil {
		t.Fatalf("capture client: %v", err)
	}

	base := time.Date(2024, 12, 4, 15, 0, 0, 0, time.UTC)
	h := emit.NewHistogram([]float64{0.1, 1})
	h.Observe(0.2)
	h.Observe(2)
	metrics := []emit.Metric{
		{Service: model.ServiceMail01, Name: "smtp.delivery.attempts_total",
			Unit: "{attempt}", Instrument: model.Counter, Time: base, Start: base,
			Value: 7, Attrs: map[string]string{"code": "550"}},
		{Service: model.ServiceMail01, Name: "dovecot.imap.command.duration",
			Unit: "s", Instrument: model.Histogram, Time: base, Start: base,
			Histogram: h, Attrs: map[string]string{"command": "FETCH"}},
	}
	if err := c.Metrics(context.Background(), metrics); err != nil {
		t.Fatalf("metrics: %v", err)
	}
	if err := c.Logs(context.Background(), []emit.Log{{
		Service: model.ServiceMail01, Time: base, Severity: "WARN",
		Body:  "postfix/smtp: status=deferred (550 5.7.1 SPAM filter)",
		Attrs: emit.Attrs("queue", "deferred"),
	}}); err != nil {
		t.Fatalf("logs: %v", err)
	}
	if err := c.Spans(context.Background(), []emit.Span{{
		Service: model.ServiceNewsletter, Name: "newsletter campaign",
		TraceID: []byte{1}, SpanID: []byte{2}, Kind: emit.KindProducer,
		Start: base, End: base.Add(time.Minute), Status: emit.StatusOK,
		Attrs: emit.Attrs("newsletter.recipients", 12400),
	}}); err != nil {
		t.Fatalf("spans: %v", err)
	}
	if err := c.Close(context.Background()); err != nil {
		t.Fatalf("close: %v", err)
	}

	metricRows := readJSONL(t, filepath.Join(dir, "metrics.jsonl"))
	if len(metricRows) != 2 {
		t.Fatalf("want 2 metric rows, got %d", len(metricRows))
	}
	if metricRows[0]["kind"] != "metric" {
		t.Fatalf("kind = %v", metricRows[0]["kind"])
	}
	if metricRows[1]["type"] != "histogram" {
		t.Fatalf("second row type = %v", metricRows[1]["type"])
	}
	if metricRows[1]["temporality"] != "cumulative" {
		t.Fatalf("histogram must be cumulative, got %v", metricRows[1]["temporality"])
	}
	hist, ok := metricRows[1]["histogram"].(map[string]any)
	if !ok {
		t.Fatalf("histogram payload missing: %v", metricRows[1])
	}
	if hist["count"].(float64) != 2 {
		t.Fatalf("histogram count = %v", hist["count"])
	}

	if logs := readJSONL(t, filepath.Join(dir, "logs.jsonl")); len(logs) != 1 {
		t.Fatalf("want 1 log row, got %d", len(logs))
	}
	if spans := readJSONL(t, filepath.Join(dir, "spans.jsonl")); len(spans) != 1 {
		t.Fatalf("want 1 span row, got %d", len(spans))
	}

	body, err := os.ReadFile(filepath.Join(dir, "capture.json"))
	if err != nil {
		t.Fatalf("capture.json: %v", err)
	}
	if !strings.Contains(string(body), `"spans": 1`) {
		t.Fatalf("capture summary does not count the span: %s", body)
	}
}

// TestCaptureIsBlindByDefault is the property the evaluation depends on: an
// agent must not be able to read the fault variant off a resource attribute.
func TestCaptureIsBlindByDefault(t *testing.T) {
	base := time.Date(2024, 12, 4, 15, 0, 0, 0, time.UTC)
	send := func(t *testing.T, simTags bool) map[string]any {
		t.Helper()
		dir := t.TempDir()
		c, err := New(context.Background(), Config{
			CaptureDir: dir, Scenario: "newsletter-leak", Variant: "leak-to-field",
			Seed: 20241201, SimTags: simTags,
		})
		if err != nil {
			t.Fatalf("capture client: %v", err)
		}
		if err := c.Metrics(context.Background(), []emit.Metric{{
			Service: model.ServiceShopWeb, Name: "http.server.request.count",
			Unit: "{request}", Instrument: model.Counter, Time: base, Start: base,
			Value: 1, Attrs: map[string]string{"http.route": "/"},
		}}); err != nil {
			t.Fatalf("metrics: %v", err)
		}
		if err := c.Close(context.Background()); err != nil {
			t.Fatalf("close: %v", err)
		}
		rows := readJSONL(t, filepath.Join(dir, "metrics.jsonl"))
		return rows[0]["resource"].(map[string]any)
	}

	blind := send(t, false)
	for _, key := range []string{"shop_sim.synthetic", "shop_sim.scenario", "shop_sim.variant", "shop_sim.seed"} {
		if _, ok := blind[key]; ok {
			t.Fatalf("blind capture leaks %s: %v", key, blind)
		}
	}
	if blind["service.name"] != model.ServiceShopWeb {
		t.Fatalf("service.name missing: %v", blind)
	}
	if blind["deployment.environment.name"] == "" {
		t.Fatalf("deployment.environment.name missing: %v", blind)
	}

	tagged := send(t, true)
	if tagged["shop_sim.variant"] != "leak-to-field" {
		t.Fatalf("--simtags did not keep the identity block: %v", tagged)
	}
}

func readJSONL(t *testing.T, path string) []map[string]any {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer f.Close()
	var out []map[string]any
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 1<<20), 8<<20)
	for scanner.Scan() {
		if len(strings.TrimSpace(scanner.Text())) == 0 {
			continue
		}
		var row map[string]any
		if err := json.Unmarshal(scanner.Bytes(), &row); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		out = append(out, row)
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return out
}
