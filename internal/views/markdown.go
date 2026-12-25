package views

import (
	"context"
	"io"
	"strings"

	"github.com/a-h/templ"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/text"
)

var md = goldmark.New(goldmark.WithExtensions(extension.GFM))

func markdown(source string) templ.Component {
	return templ.ComponentFunc(func(ctx context.Context, w io.Writer) (err error) {
		if err := md.Convert([]byte(source), w); err != nil {
			return err
		}

		return nil
	})
}

// conclusion returns the first paragraph of a markdown source as plain text, or
// the raw source if it has none.
func conclusion(source string) string {
	src := []byte(source)
	var para ast.Node
	out := strings.Builder{}
	_ = ast.Walk(md.Parser().Parse(text.NewReader(src)), func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if n == para {
			return ast.WalkStop, nil
		}
		if !entering {
			return ast.WalkContinue, nil
		}
		switch n := n.(type) {
		case *ast.Paragraph, *ast.TextBlock:
			para = n
		case *ast.Text:
			if para != nil {
				out.Write(n.Value(src))
				if n.SoftLineBreak() || n.HardLineBreak() {
					out.WriteByte(' ')
				}
			}
		case *ast.AutoLink:
			if para != nil {
				out.Write(n.Label(src))
			}
		}
		return ast.WalkContinue, nil
	})
	if para == nil {
		return strings.TrimSpace(source)
	}
	return out.String()
}
