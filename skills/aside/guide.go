// Package asideguide embeds the instructions that harness skill loaders read from SKILL.md.
package asideguide

import (
	_ "embed"
	"strings"
)

//go:embed SKILL.md
var text string

// Body is the skill without its front matter, for "aside guide".
func Body() string {
	if rest, ok := strings.CutPrefix(text, "---\n"); ok {
		if _, body, ok := strings.Cut(rest, "\n---\n"); ok {
			return strings.TrimLeft(body, "\n")
		}
	}
	return text
}
