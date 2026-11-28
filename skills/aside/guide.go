// Package asideguide embeds the same instructions that the provider skill loaders read.
package asideguide

import _ "embed"

//go:embed SKILL.md
var Text string
