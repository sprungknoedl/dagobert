package views

import (
	"testing"

	"github.com/sprungknoedl/dagobert/internal/model"
	"github.com/stretchr/testify/assert"
)

// TestHighlighter checks that the single-pass replacer wraps each value once,
// prefers the longest overlapping value, escapes the rest of the text, matches
// values containing HTML special characters and ignores empty addresses.
func TestHighlighter(t *testing.T) {
	assets := []model.Asset{{Name: "DC01", Addr: "10.0.0.5"}, {Name: "WS01"}}
	indicators := []model.Indicator{{Value: "evil.com"}, {Value: "www.evil.com"}, {Value: "a&b"}, {Value: "font"}}
	hl := highlighter(assets, indicators)
	span := func(v string) string { return "<span class='font-mono font-semibold text-xs'>" + v + "</span>" }

	assert.Equal(t,
		span("DC01")+" ("+span("10.0.0.5")+") called "+span("www.evil.com")+" and "+span("evil.com"),
		hl.Replace("DC01 (10.0.0.5) called www.evil.com and evil.com"))
	assert.Equal(t, "&lt;b&gt; &#34;x&#39; "+span("a&amp;b"), hl.Replace(`<b> "x' a&b`))
	assert.Equal(t, span("font")+" size", hl.Replace("font size"), "values inside inserted markup are not wrapped again")
	assert.Equal(t, "nothing here", hl.Replace("nothing here"))
}
