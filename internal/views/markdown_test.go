package views

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestConclusion(t *testing.T) {
	for source, want := range map[string]string{
		"":                                       "",
		"**Yes.** From `DC01`\nto a_b.\n\nMore.": "Yes. From DC01 to a_b.",
		"## Summary\n\nIt [was](http://x) so.":   "It was so.",
		"- first\n- second":                      "first",
		"see https://example.com now":            "see https://example.com now",
		"```\nwhoami\n```":                       "```\nwhoami\n```",
	} {
		assert.Equal(t, want, conclusion(source), source)
	}
}
