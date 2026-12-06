package sim

import (
	"strings"
	"testing"

	"github.com/rudisstein/shop-sim/internal/emit"
	"github.com/rudisstein/shop-sim/internal/model"
)

// spansOf returns the spans one service emitted.
func spansOf(rec *recorder, service string) []emit.Span {
	var out []emit.Span
	for _, s := range rec.spans {
		if s.Service == service {
			out = append(out, s)
		}
	}
	return out
}

func spanAttr(s emit.Span, key string) (any, bool) {
	for _, a := range s.Attrs {
		if a.Key == key {
			return a.Val, true
		}
	}
	return nil, false
}

// TestUntracedServicesStayUntraced pins the deliberate correlation gap: the MTA
// and the helpdesk have no OpenTelemetry instrumentation, so the retries and the
// 550s exist only in logs that carry no trace id.
func TestUntracedServicesStayUntraced(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})
	for _, svc := range model.UntracedServices() {
		if got := spansOf(rec, svc); len(got) != 0 {
			t.Fatalf("%s emitted %d spans although it is untraced (first: %q)", svc, len(got), got[0].Name)
		}
	}
	// And the traces that do exist for the mail path come from the shop side.
	if len(spansOf(rec, model.ServiceMailRelay)) == 0 {
		t.Fatal("the SMTP client path emitted no spans")
	}
}

// TestCampaignTraceAndSubmissions checks the shape of the one campaign trace: a
// single job span carrying the recipient count, with the sampled SMTP
// submissions as its children, all of them successful - the trace proves the
// messages left the shop, and nothing more.
func TestCampaignTraceAndSubmissions(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})

	var job *emit.Span
	for i := range rec.spans {
		if rec.spans[i].Name == "newsletter campaign" {
			if job != nil {
				t.Fatal("more than one campaign span in a single run")
			}
			job = &rec.spans[i]
		}
	}
	if job == nil {
		t.Fatal("no campaign span")
	}
	if job.Service != model.ServiceNewsletter {
		t.Fatalf("campaign span belongs to %q", job.Service)
	}
	if v, _ := spanAttr(*job, "newsletter.recipients"); v != 12400 {
		t.Fatalf("newsletter.recipients = %v", v)
	}
	if v, _ := spanAttr(*job, "newsletter.mode"); v != "to_field" {
		t.Fatalf("newsletter.mode = %v, want the disclosure mode", v)
	}
	if job.End.Before(job.Start) {
		t.Fatal("campaign span ends before it starts")
	}

	children := 0
	for _, sp := range spansOf(rec, model.ServiceMailRelay) {
		if string(sp.ParentSpanID) != string(job.SpanID) {
			continue
		}
		children++
		if string(sp.TraceID) != string(job.TraceID) {
			t.Fatal("a submission carries a different trace id than its job")
		}
		if sp.Start.Before(job.Start) || sp.End.After(job.End) {
			t.Fatalf("submission %s..%s falls outside the job span %s..%s",
				sp.Start, sp.End, job.Start, job.End)
		}
		if sp.Status != emit.StatusOK {
			t.Fatalf("submission reported %v, but the MTA accepted it", sp.Status)
		}
		if sp.Kind != emit.KindClient {
			t.Fatalf("submission kind = %d, want a client span", sp.Kind)
		}
	}
	if children < 100 {
		t.Fatalf("only %d sampled submissions under the campaign span", children)
	}
}

// TestSubmissionQueueIDsMatchTheMTALog is the correlation the students are meant
// to do by hand: a span has no way into the MTA, but the queue id it carries
// appears in the MTA log line for the same message.
func TestSubmissionQueueIDsMatchTheMTALog(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})

	logged := map[string]bool{}
	for _, l := range logsOf(rec, model.ServiceMail01) {
		for _, f := range strings.Fields(l.Body) {
			logged[strings.TrimSuffix(f, ":")] = true
		}
	}

	checked := 0
	for _, sp := range spansOf(rec, model.ServiceMailRelay) {
		id, ok := spanAttr(sp, "email.queue_id")
		if !ok {
			continue
		}
		checked++
		if !logged[id.(string)] {
			t.Fatalf("no MTA log line carries the queue id %v of span %s", id, sp.SpanID)
		}
	}
	if checked < 100 {
		t.Fatalf("only %d submissions carry a queue id", checked)
	}
}

// TestPipelineTraces checks the CI traces: a successful build/deploy with one
// child per stage, and the two failures that tell the rollback story.
func TestPipelineTraces(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})
	spans := spansOf(rec, model.ServiceDelivery)
	if len(spans) < 8 {
		t.Fatalf("only %d delivery spans", len(spans))
	}

	type root struct {
		name   string
		status emit.StatusCode
		stages map[string]bool
	}
	roots := map[string]*root{}
	bySpanID := map[string]*root{}
	for _, sp := range spans {
		if len(sp.ParentSpanID) == 0 {
			r := &root{name: sp.Name, status: sp.Status, stages: map[string]bool{}}
			roots[sp.Name] = r
			bySpanID[string(sp.SpanID)] = r
			continue
		}
		if r, ok := bySpanID[string(sp.ParentSpanID)]; ok {
			if stage, ok := spanAttr(sp, "delivery.stage"); ok {
				r.stages[stage.(string)] = true
			}
			if sp.Status == emit.StatusError && r.status != emit.StatusError {
				t.Fatalf("%s reports success although a job failed", r.name)
			}
		}
	}

	deploy, ok := roots["pipeline #1184"]
	if !ok {
		t.Fatal("no deploy pipeline trace")
	}
	if deploy.status != emit.StatusOK {
		t.Fatalf("the deploy pipeline reports %v", deploy.status)
	}
	for _, stage := range []string{"build", "push", "deploy"} {
		if !deploy.stages[stage] {
			t.Fatalf("deploy pipeline has no %q stage", stage)
		}
	}

	for name, want := range map[string]emit.StatusCode{
		"pipeline #1189": emit.StatusError, // rebuild from the old tag
		"pipeline #1190": emit.StatusError, // roll back to the old image
	} {
		r, ok := roots[name]
		if !ok {
			t.Fatalf("no %s trace", name)
		}
		if r.status != want {
			t.Fatalf("%s status = %v, want error", name, r.status)
		}
	}
}
