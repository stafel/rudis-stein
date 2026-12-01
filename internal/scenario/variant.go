package scenario

import (
	"fmt"
	"sort"
	"strings"

	"github.com/rudisstein/shop-sim/internal/rng"
)

// Axis names. These appear on the command line via --set and in `variants`.
const (
	AxisRecipientDisclosure = "recipient_disclosure"
	AxisMTAFault            = "mta_fault"
	AxisQueueDriver         = "queue_driver"
	AxisRecovery            = "recovery"
	AxisOperatorAction      = "operator_action"
)

// Axis values.
const (
	// DisclosureToField puts all 12400 addresses in To:, exactly like the
	// postmortem. DisclosureBCC is the correct handling.
	DisclosureToField           = "to_field"
	DisclosureBCC               = "bcc_ok"
	DisclosureBCCMissingToEmpty = "bcc_missing_to_empty"

	// MTAFaultRetryOn550 ignores a permanent 5xx and retries forever, which is
	// what fills the spool. MTAFaultBounceAfter5xx honours it and generates a
	// bounce. MTAFaultNone means the campaign delivers cleanly.
	MTAFaultRetryOn550     = "retry_on_550"
	MTAFaultBounceAfter5xx = "bounce_after_5xx"
	MTAFaultNone           = "none"

	// QueueNewsletterFlood fills the queue with the campaign burst;
	// QueueReputationOnly uses a normal trickle against a blocked source IP.
	QueueNewsletterFlood = "newsletter_flood"
	QueueReputationOnly  = "reputation_only"

	// RecoveryFalseHope clears the queue on restart and refills it.
	// RecoveryTrue returns to baseline.
	RecoveryFalseHope = "restart_false_hope"
	RecoveryTrue      = "restart_true"

	// OperatorDBDelete runs a destructive statement on production (shop down).
	// OperatorFeatureFlag disables the feature safely (shop stays up).
	OperatorDBDelete    = "db_delete_where"
	OperatorFeatureFlag = "feature_flag_disable"
	OperatorNone        = "none"
)

// Axes is the fault description of a variant. Every field is a closed set.
type Axes struct {
	RecipientDisclosure string `yaml:"recipient_disclosure"`
	MTAFault            string `yaml:"mta_fault"`
	QueueDriver         string `yaml:"queue_driver"`
	Recovery            string `yaml:"recovery"`
	OperatorAction      string `yaml:"operator_action"`
}

// Variant is a named preset over the fault axes.
type Variant struct {
	Description string   `yaml:"description"`
	Teaches     []string `yaml:"teaches"`
	Axes        Axes     `yaml:"axes"`
}

// AxisDef describes one axis: its allowed values and how to read/write it.
type AxisDef struct {
	Name   string
	Values []string
	Doc    string
	Get    func(Axes) string
	Set    func(*Axes, string)
}

// AxisDefs returns the axis registry in display order.
func AxisDefs() []AxisDef {
	return []AxisDef{
		{
			Name:   AxisRecipientDisclosure,
			Values: []string{DisclosureToField, DisclosureBCC, DisclosureBCCMissingToEmpty},
			Doc:    "how the 12400 recipients appear in the message header",
			Get:    func(a Axes) string { return a.RecipientDisclosure },
			Set:    func(a *Axes, v string) { a.RecipientDisclosure = v },
		},
		{
			Name:   AxisMTAFault,
			Values: []string{MTAFaultRetryOn550, MTAFaultBounceAfter5xx, MTAFaultNone},
			Doc:    "how the MTA handles a permanent 550",
			Get:    func(a Axes) string { return a.MTAFault },
			Set:    func(a *Axes, v string) { a.MTAFault = v },
		},
		{
			Name:   AxisQueueDriver,
			Values: []string{QueueNewsletterFlood, QueueReputationOnly},
			Doc:    "what feeds the mail queue",
			Get:    func(a Axes) string { return a.QueueDriver },
			Set:    func(a *Axes, v string) { a.QueueDriver = v },
		},
		{
			Name:   AxisRecovery,
			Values: []string{RecoveryFalseHope, RecoveryTrue},
			Doc:    "whether the Wednesday restart actually fixes the queue",
			Get:    func(a Axes) string { return a.Recovery },
			Set:    func(a *Axes, v string) { a.Recovery = v },
		},
		{
			Name:   AxisOperatorAction,
			Values: []string{OperatorDBDelete, OperatorFeatureFlag, OperatorNone},
			Doc:    "what the on-call developer does to \"disable the feature\"",
			Get:    func(a Axes) string { return a.OperatorAction },
			Set:    func(a *Axes, v string) { a.OperatorAction = v },
		},
	}
}

// Get returns the value of a named axis.
func (a Axes) Get(name string) (string, bool) {
	for _, d := range AxisDefs() {
		if d.Name == name {
			return d.Get(a), true
		}
	}
	return "", false
}

// Set assigns a named axis, validating the value.
func (a *Axes) Set(name, value string) error {
	for _, d := range AxisDefs() {
		if d.Name != name {
			continue
		}
		if !contains(d.Values, value) {
			return fmt.Errorf("axis %s: invalid value %q (allowed: %s)", name, value, strings.Join(d.Values, ", "))
		}
		d.Set(a, value)
		return nil
	}
	return fmt.Errorf("unknown axis %q (known: %s)", name, strings.Join(AxisNames(), ", "))
}

// Validate checks that every axis holds an allowed value.
func (a Axes) Validate() error {
	for _, d := range AxisDefs() {
		v := d.Get(a)
		if !contains(d.Values, v) {
			return fmt.Errorf("axis %s: invalid value %q (allowed: %s)", d.Name, v, strings.Join(d.Values, ", "))
		}
	}
	return nil
}

// Pairs returns "axis=value" strings in registry order.
func (a Axes) Pairs() []string {
	defs := AxisDefs()
	out := make([]string, 0, len(defs))
	for _, d := range defs {
		out = append(out, d.Name+"="+d.Get(a))
	}
	return out
}

// AxisNames lists the axis names in registry order.
func AxisNames() []string {
	defs := AxisDefs()
	out := make([]string, 0, len(defs))
	for _, d := range defs {
		out = append(out, d.Name)
	}
	return out
}

// ResolveOptions selects a point in the fault space.
type ResolveOptions struct {
	// Variant names a preset. Empty means the scenario's default.
	Variant string
	// Randomize draws every axis from the seed instead of using a preset.
	Randomize bool
	// Set applies "axis=value" overrides after the base is chosen.
	Set []string
	// Seed keys the randomized draw. Same seed, same axes, always.
	Seed uint64
}

// Resolution is the effective fault set for a run.
type Resolution struct {
	// Base is the preset name the axes started from, empty when randomized.
	Base string
	// Axes is the effective fault set.
	Axes Axes
	// Random reports that the axes were drawn from the seed.
	Random bool
	// Overrides records the applied --set values, in order.
	Overrides []string
	// Teaches is copied from the base preset, empty when randomized.
	Teaches []string
	// Description explains the resolution for logs and `plan`.
	Description string
}

// Resolve computes the effective axes for the options.
func (s *Scenario) Resolve(opts ResolveOptions) (Resolution, error) {
	var res Resolution

	switch {
	case opts.Randomize && opts.Variant != "":
		return res, fmt.Errorf("--randomize-variant and --variant are mutually exclusive")
	case opts.Randomize:
		res.Random = true
		res.Base = ""
		res.Description = fmt.Sprintf("randomized axes, seed %d", opts.Seed)
		for _, d := range AxisDefs() {
			// One draw per axis, keyed by the axis name so that adding an
			// axis later cannot change the outcome of the existing ones.
			pick := int(rng.New(opts.Seed).Uint64("variant", d.Name) % uint64(len(d.Values)))
			if err := res.Axes.Set(d.Name, d.Values[pick]); err != nil {
				return res, err
			}
		}
	default:
		name := opts.Variant
		if name == "" {
			name = s.DefaultVariant
		}
		v, ok := s.Variants[name]
		if !ok {
			return res, fmt.Errorf("unknown variant %q (known: %s)", name, strings.Join(s.names, ", "))
		}
		res.Base = name
		res.Axes = v.Axes
		res.Teaches = v.Teaches
		res.Description = v.Description
	}

	for _, override := range opts.Set {
		axis, value, ok := strings.Cut(override, "=")
		if !ok {
			return res, fmt.Errorf("--set %q: expected axis=value", override)
		}
		if err := res.Axes.Set(strings.TrimSpace(axis), strings.TrimSpace(value)); err != nil {
			return res, err
		}
		res.Overrides = append(res.Overrides, strings.TrimSpace(axis)+"="+strings.TrimSpace(value))
	}

	if err := res.Axes.Validate(); err != nil {
		return res, err
	}
	return res, nil
}

// Name is a short label for the resolution, used in logs and metadata
// attributes of the emitted telemetry.
func (r Resolution) Name() string {
	switch {
	case r.Random:
		return "randomized"
	case len(r.Overrides) > 0 && r.Base == "":
		return "custom"
	case len(r.Overrides) > 0:
		return r.Base + "+custom"
	default:
		return r.Base
	}
}

// Summary renders the effective axes as a stable one-liner.
func (r Resolution) Summary() string {
	return r.Name() + " (" + strings.Join(r.Axes.Pairs(), ", ") + ")"
}

// VariantMatrix renders all presets as a table for `shop-sim variants`.
func (s *Scenario) VariantMatrix() string {
	defs := AxisDefs()
	head := make([]string, 0, len(defs)+1)
	head = append(head, "variant")
	for _, d := range defs {
		head = append(head, d.Name)
	}

	rows := [][]string{head}
	for _, name := range s.names {
		v := s.Variants[name]
		row := []string{name}
		if name == s.DefaultVariant {
			row[0] += " *"
		}
		for _, d := range defs {
			row = append(row, d.Get(v.Axes))
		}
		rows = append(rows, row)
	}

	widths := make([]int, len(head))
	for _, row := range rows {
		for i, cell := range row {
			if len(cell) > widths[i] {
				widths[i] = len(cell)
			}
		}
	}

	var b strings.Builder
	for _, row := range rows {
		for i, cell := range row {
			b.WriteString(pad(cell, widths[i]))
			if i < len(row)-1 {
				b.WriteString("  ")
			}
		}
		b.WriteString("\n")
	}
	return b.String()
}

// AxisHelp renders the axis registry with allowed values, for `variants -h`.
func AxisHelp() string {
	var b strings.Builder
	for _, d := range AxisDefs() {
		fmt.Fprintf(&b, "  %-22s %s\n", d.Name, d.Doc)
		fmt.Fprintf(&b, "  %-22s values: %s\n", "", strings.Join(d.Values, " | "))
	}
	return b.String()
}

// SortedValues returns the allowed values of an axis.
func SortedValues(axis string) []string {
	for _, d := range AxisDefs() {
		if d.Name == axis {
			out := append([]string(nil), d.Values...)
			sort.Strings(out)
			return out
		}
	}
	return nil
}

func contains(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

func pad(s string, width int) string {
	if len(s) >= width {
		return s
	}
	return s + strings.Repeat(" ", width-len(s))
}
