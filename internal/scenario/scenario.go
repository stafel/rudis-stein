// Package scenario loads incident definitions and resolves fault variants.
//
// A scenario file carries the cast and the story timeline (phase durations).
// Variants carry faults only: no preset may change a timing, a service name or
// a metric name, so that exercises and the facilitator answer key stay valid
// across every preset.
package scenario

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/rudisstein/shop-sim/scenarios"
	"gopkg.in/yaml.v3"
)

// APIVersion is the only schema version this binary understands.
const APIVersion = "sim/v1"

// Duration is a time.Duration that unmarshals from strings like "90m" or "16h".
type Duration struct {
	time.Duration
}

// UnmarshalYAML parses a duration string. Bare numbers are rejected so that a
// unit mistake in a scenario file fails loudly instead of silently meaning
// minutes or seconds.
func (d *Duration) UnmarshalYAML(node *yaml.Node) error {
	var s string
	if err := node.Decode(&s); err != nil {
		return fmt.Errorf("duration must be a string such as \"90m\": %w", err)
	}
	parsed, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", s, err)
	}
	if parsed <= 0 {
		return fmt.Errorf("duration %q must be positive", s)
	}
	d.Duration = parsed
	return nil
}

// MarshalYAML renders the duration back as a string.
func (d Duration) MarshalYAML() (any, error) { return d.Duration.String(), nil }

// Kind is the emission behaviour of a phase.
type Kind string

const (
	// KindActive phases emit signals.
	KindActive Kind = "active"
	// KindIdle phases emit nothing but still advance world state.
	KindIdle Kind = "idle"
)

// Metadata identifies the incident.
type Metadata struct {
	Name        string `yaml:"name"`
	Description string `yaml:"description"`
	// Seed makes every run reproducible. The same seed always produces the
	// same data, whatever the speed or anchor.
	Seed uint64 `yaml:"seed"`
	// StoryOrigin is the wall-clock time of story offset 0, used by
	// --anchor historical only.
	StoryOrigin string `yaml:"story_origin"`
}

// OriginTime parses StoryOrigin.
func (m Metadata) OriginTime() (time.Time, error) {
	if m.StoryOrigin == "" {
		return time.Time{}, fmt.Errorf("metadata.story_origin is required for --anchor historical")
	}
	t, err := time.Parse(time.RFC3339, m.StoryOrigin)
	if err != nil {
		return time.Time{}, fmt.Errorf("metadata.story_origin: %w", err)
	}
	return t, nil
}

// Cast holds the fictional facts the emitters and the exercises rely on.
type Cast struct {
	Company           string   `yaml:"company"`
	ShopFQDN          string   `yaml:"shop_fqdn"`
	MailHost          string   `yaml:"mail_host"`
	Subscribers       int      `yaml:"subscribers"`
	MessageBytes      int64    `yaml:"message_bytes"`
	BlockedRecipients int      `yaml:"blocked_recipients"`
	BlockedDomains    []string `yaml:"blocked_domains"`
	ExternalDomains   []string `yaml:"external_domains"`
	SpoolMaxBytes     int64    `yaml:"spool_max_bytes"`
	LocalMailboxes    []string `yaml:"local_mailboxes"`
	NewsletterID      string   `yaml:"newsletter_id"`
	DeployVersion     string   `yaml:"deploy_version"`
	PreviousVersion   string   `yaml:"previous_version"`
	BackupLabel       string   `yaml:"backup_label"`
}

// Cluster is the platform the shop runs on. It exists because the data already
// speaks Kubernetes - the deploy log runs `kubectl -n shop set image` and the
// rollout reports pods - and a dataset that names a deployment without ever
// showing a pod is a dataset whose owner will ask where the cluster metrics are.
type Cluster struct {
	Name      string   `yaml:"name"`
	Namespace string   `yaml:"namespace"`
	Nodes     []string `yaml:"nodes"`
}

// Volume scales traffic and fan-out. It never changes the story or its timings.
type Volume struct {
	BaselineRPS    float64  `yaml:"baseline_rps"`
	MetricInterval Duration `yaml:"metric_interval"`
	SpanSampling   float64  `yaml:"span_sampling"`
	ProfileVM      float64  `yaml:"profile_vm"`
	ProfileSmall   float64  `yaml:"profile_small"`
}

// Phase is one row of the story timeline.
type Phase struct {
	ID         string   `yaml:"id"`
	Kind       Kind     `yaml:"kind"`
	Duration   Duration `yaml:"duration"`
	StoryLabel string   `yaml:"story_label"`
	Label      string   `yaml:"label"`
	Note       string   `yaml:"note"`
}

// Scenario is a loaded, validated incident definition.
type Scenario struct {
	APIVersion     string              `yaml:"apiVersion"`
	Metadata       Metadata            `yaml:"metadata"`
	Cast           Cast                `yaml:"cast"`
	Cluster        Cluster             `yaml:"cluster"`
	Volume         Volume              `yaml:"volume"`
	DefaultVariant string              `yaml:"default_variant"`
	Variants       map[string]*Variant `yaml:"variants"`
	Phases         []*Phase            `yaml:"phases"`

	source string   // where it was loaded from, for messages
	names  []string // sorted variant names
}

// Source reports where the scenario was loaded from.
func (s *Scenario) Source() string { return s.source }

// Load loads a scenario by name (embedded) or by file path. A reference
// containing a path separator or ending in .yaml/.yml is treated as a file.
func Load(ref string) (*Scenario, error) {
	if ref == "" {
		return nil, fmt.Errorf("scenario reference is empty")
	}
	if strings.ContainsRune(ref, filepath.Separator) ||
		strings.HasSuffix(ref, ".yaml") || strings.HasSuffix(ref, ".yml") {
		return loadFile(ref)
	}
	f, err := scenarios.FS.Open(ref + ".yaml")
	if err != nil {
		return nil, fmt.Errorf("unknown scenario %q (try one of: %s)", ref, strings.Join(Names(), ", "))
	}
	defer f.Close()
	sc, err := decode(f, "embedded:"+ref+".yaml")
	if err != nil {
		return nil, err
	}
	return sc, nil
}

// Names lists the embedded scenarios.
func Names() []string {
	entries, err := fs.Glob(scenarios.FS, "*.yaml")
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, strings.TrimSuffix(path.Base(e), ".yaml"))
	}
	sort.Strings(out)
	return out
}

func loadFile(p string) (*Scenario, error) {
	f, err := os.Open(p)
	if err != nil {
		return nil, fmt.Errorf("open scenario: %w", err)
	}
	defer f.Close()
	return decode(f, p)
}

func decode(r io.Reader, source string) (*Scenario, error) {
	dec := yaml.NewDecoder(r)
	dec.KnownFields(true) // a typo in a scenario file must fail loudly
	var sc Scenario
	if err := dec.Decode(&sc); err != nil {
		return nil, fmt.Errorf("%s: %w", source, err)
	}
	sc.source = source
	if err := sc.validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", source, err)
	}
	sc.names = make([]string, 0, len(sc.Variants))
	for name := range sc.Variants {
		sc.names = append(sc.names, name)
	}
	sort.Strings(sc.names)
	return &sc, nil
}

func (s *Scenario) validate() error {
	if s.APIVersion != APIVersion {
		return fmt.Errorf("apiVersion %q is not supported, want %q", s.APIVersion, APIVersion)
	}
	if s.Metadata.Name == "" {
		return fmt.Errorf("metadata.name is required")
	}
	if s.Metadata.Seed == 0 {
		return fmt.Errorf("metadata.seed must be set; determinism is a requirement")
	}
	if s.Cast.Subscribers <= 0 {
		return fmt.Errorf("cast.subscribers must be positive")
	}
	if s.Volume.MetricInterval.Duration <= 0 {
		return fmt.Errorf("volume.metric_interval must be positive")
	}
	if s.Volume.BaselineRPS < 0 {
		return fmt.Errorf("volume.baseline_rps must not be negative")
	}
	if len(s.Phases) == 0 {
		return fmt.Errorf("at least one phase is required")
	}
	// The cluster block defaults to something plausible: a scenario that never
	// mentions a platform still has to produce pods with a namespace and a node,
	// because every pod-shaped signal needs them.
	if s.Cluster.Namespace == "" {
		s.Cluster.Namespace = "shop"
	}
	if s.Cluster.Name == "" {
		s.Cluster.Name = "shop-lab"
	}
	if len(s.Cluster.Nodes) == 0 {
		s.Cluster.Nodes = []string{"shop-node-1", "shop-node-2"}
	}

	seen := map[string]bool{}
	active := 0
	for i, p := range s.Phases {
		if p.ID == "" {
			return fmt.Errorf("phase %d has no id", i)
		}
		if seen[p.ID] {
			return fmt.Errorf("duplicate phase id %q", p.ID)
		}
		seen[p.ID] = true
		switch p.Kind {
		case KindActive:
			active++
		case KindIdle:
		default:
			return fmt.Errorf("phase %q: kind %q must be %q or %q", p.ID, p.Kind, KindActive, KindIdle)
		}
		if p.Duration.Duration <= 0 {
			return fmt.Errorf("phase %q: duration must be positive", p.ID)
		}
	}
	if active == 0 {
		return fmt.Errorf("at least one active phase is required")
	}

	if len(s.Variants) == 0 {
		return fmt.Errorf("at least one variant is required")
	}
	if s.DefaultVariant == "" {
		return fmt.Errorf("default_variant is required")
	}
	if _, ok := s.Variants[s.DefaultVariant]; !ok {
		return fmt.Errorf("default_variant %q is not defined", s.DefaultVariant)
	}
	for name, v := range s.Variants {
		if v == nil {
			return fmt.Errorf("variant %q is empty", name)
		}
		if err := v.Axes.Validate(); err != nil {
			return fmt.Errorf("variant %q: %w", name, err)
		}
	}
	return nil
}

// VariantNames returns the sorted variant names.
func (s *Scenario) VariantNames() []string { return s.names }

// StoryDuration is the total story length including idle phases.
func (s *Scenario) StoryDuration() time.Duration {
	var d time.Duration
	for _, p := range s.Phases {
		d += p.Duration.Duration
	}
	return d
}

// ActiveDuration is the emit-worthy story length, i.e. the time the compressed
// window is mapped onto.
func (s *Scenario) ActiveDuration() time.Duration {
	var d time.Duration
	for _, p := range s.Phases {
		if p.Kind == KindActive {
			d += p.Duration.Duration
		}
	}
	return d
}

// Phase returns a phase by id.
func (s *Scenario) Phase(id string) (*Phase, error) {
	for _, p := range s.Phases {
		if p.ID == id {
			return p, nil
		}
	}
	return nil, fmt.Errorf("unknown phase %q (known: %s)", id, strings.Join(s.PhaseIDs(), ", "))
}

// PhaseIDs lists phase ids in story order.
func (s *Scenario) PhaseIDs() []string {
	out := make([]string, 0, len(s.Phases))
	for _, p := range s.Phases {
		out = append(out, p.ID)
	}
	return out
}

// StoryOffset returns the story offset at which the given phase starts.
func (s *Scenario) StoryOffset(id string) (time.Duration, error) {
	var off time.Duration
	for _, p := range s.Phases {
		if p.ID == id {
			return off, nil
		}
		off += p.Duration.Duration
	}
	return 0, fmt.Errorf("unknown phase %q", id)
}
