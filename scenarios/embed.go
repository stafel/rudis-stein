// Package scenarios embeds the incident definitions shipped with the binary.
// They can be overridden on the command line with --scenario <path>.
package scenarios

import "embed"

// FS holds the YAML incident definitions.
//
//go:embed *.yaml
var FS embed.FS
