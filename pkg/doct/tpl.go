// Package doct renders Office (docx/xlsx/pptx/odt/ods/odp) report templates by patching their XML in place.
package doct

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"text/template"
	"text/template/parse"
	"time"
)

type Template interface {
	Name() string
	Type() string
	Ext() string
	Render(w io.Writer, data any, funcs template.FuncMap) error
}

type Processor func(header *zip.FileHeader, r io.Reader, w io.Writer) error

// processZip streams every entry of the zip through fn, except entries named in drop.
func processZip(r io.ReaderAt, size int64, w io.Writer, drop map[string]bool, fn Processor) error {
	zr, err := zip.NewReader(r, size)
	if err != nil {
		return err
	}

	zw := zip.NewWriter(w)

	for _, item := range zr.File {
		if drop[item.Name] {
			continue
		}
		err = func() error {
			ir, err := item.Open()
			if err != nil {
				return err
			}
			defer ir.Close()

			// Use a deterministic timestamp for reproducible archives
			hdr := &zip.FileHeader{
				Name:     item.Name,
				Method:   zip.Deflate,
				Modified: time.Unix(0, 0).UTC(),
			}
			target, err := zw.CreateHeader(hdr)
			if err != nil {
				return err
			}

			return fn(hdr, ir, target)
		}()
		if err != nil {
			return err
		}
	}

	return zw.Close()
}

// formatConfig describes one template format. Content parts are the zip
// entries whose text is templated; every other entry is copied unchanged.
type formatConfig struct {
	mimeType string
	content  []string // path.Match patterns for content part names

	// prepare runs at load time, before marker reconstruction. It may replace
	// zip entries (content parts are read from the replaced version) or drop
	// them from the rendered archive.
	prepare func(zr *zip.Reader) (replaced map[string][]byte, dropped map[string]bool, err error)

	// finish rewrites each rendered content part before it is written.
	finish func(rendered []byte) ([]byte, error)
}

// xlsxSheets assumes Excel's default sheet naming; resolving sheet paths
// through workbook.xml.rels is deliberately skipped.
const xlsxSheets = "xl/worksheets/sheet*.xml"

var formats = map[string]formatConfig{
	".docx": {
		mimeType: "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
		content:  []string{"word/document.xml"},
	},
	".xlsx": {
		mimeType: "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
		content:  []string{xlsxSheets},
		prepare:  prepareXlsx,
		finish:   retypeXlsx,
	},
	".pptx": {
		mimeType: "application/vnd.openxmlformats-officedocument.presentationml.presentation",
		content:  []string{"ppt/slides/slide*.xml", "ppt/notesSlides/notesSlide*.xml"},
	},
	".odt": {
		mimeType: "application/vnd.oasis.opendocument.text",
		content:  []string{"content.xml"},
	},
	".ods": {
		mimeType: "application/vnd.oasis.opendocument.spreadsheet",
		content:  []string{"content.xml"},
		finish:   retypeOds,
	},
	".odp": {
		mimeType: "application/vnd.oasis.opendocument.presentation",
		content:  []string{"content.xml"},
	},
}

type OfficeTpl struct {
	name     string
	cfg      formatConfig
	src      []byte                        // raw bytes of the template file, read once at load
	tpls     map[string]*template.Template // compiled once at load time, keyed by content part
	replaced map[string][]byte             // entries written with new bytes
	dropped  map[string]bool               // entries left out of the output
}

// escaper is the name escapeActions appends to every value-printing action.
// The leading underscore keeps it out of the documented helper set.
const escaper = "_xml"

// escapeActions appends the XML escaper to every action that prints a value,
// the way html/template does, so case data can never inject markup.
func escapeActions(n parse.Node) {
	switch n := n.(type) {
	case *parse.ListNode:
		if n == nil {
			return
		}
		for _, c := range n.Nodes {
			escapeActions(c)
		}
	case *parse.ActionNode:
		if len(n.Pipe.Decl) == 0 { // assignments print nothing
			n.Pipe.Cmds = append(n.Pipe.Cmds, &parse.CommandNode{
				NodeType: parse.NodeCommand,
				Pos:      n.Pos,
				Args:     []parse.Node{parse.NewIdentifier(escaper).SetPos(n.Pos)},
			})
		}
	case *parse.IfNode:
		escapeActions(n.List)
		escapeActions(n.ElseList)
	case *parse.RangeNode:
		escapeActions(n.List)
		escapeActions(n.ElseList)
	case *parse.WithNode:
		escapeActions(n.List)
		escapeActions(n.ElseList)
	}
}

func xmlEscape(v any) (string, error) {
	var buf bytes.Buffer
	if err := xml.EscapeText(&buf, fmt.Append(nil, v)); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// validateXML checks that the preprocessed content is still well-formed.
// Token (unlike RawToken) verifies that start and end elements match, so
// marker reconstruction or hoisting that broke the tree fails at load time
// instead of producing corrupt documents.
func validateXML(content []byte) error {
	d := xml.NewDecoder(bytes.NewReader(content))
	for {
		if _, err := d.Token(); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

// Load reads a report template and picks its format from the file extension.
func Load(filename string) (Template, error) {
	cfg, ok := formats[filepath.Ext(filename)]
	if !ok {
		return nil, fmt.Errorf("unsupported template format %q", filepath.Ext(filename))
	}

	src, err := os.ReadFile(filename)
	if err != nil {
		return nil, err
	}

	zr, err := zip.NewReader(bytes.NewReader(src), int64(len(src)))
	if err != nil {
		return nil, err
	}

	var replaced map[string][]byte
	var dropped map[string]bool
	if cfg.prepare != nil {
		replaced, dropped, err = cfg.prepare(zr)
		if err != nil {
			return nil, fmt.Errorf("template %q: %w", filename, err)
		}
	}

	funcMap := template.FuncMap{escaper: xmlEscape}
	maps.Copy(funcMap, helperFuncs)

	tpls := map[string]*template.Template{}
	for _, item := range zr.File {
		if !slices.ContainsFunc(cfg.content, func(p string) bool { ok, _ := path.Match(p, item.Name); return ok }) || dropped[item.Name] {
			continue
		}

		raw, ok := replaced[item.Name]
		if !ok {
			ir, err := item.Open()
			if err != nil {
				return nil, err
			}
			raw, err = io.ReadAll(ir)
			ir.Close()
			if err != nil {
				return nil, err
			}
		}

		processed, markers, err := reconstructMarkers(raw)
		if err != nil {
			return nil, fmt.Errorf("template %q: %w", filename, err)
		}
		hoisted, err := hoistPivots(processed, markers)
		if err != nil {
			return nil, fmt.Errorf("template %q: %w", filename, err)
		}
		if err := validateXML(hoisted); err != nil {
			return nil, fmt.Errorf("template %q: preprocessing produced invalid XML "+
				"(check for markers spanning structural boundaries): %w", filename, err)
		}

		tpl, err := template.New(item.Name).
			Option("missingkey=error").
			Funcs(funcMap).
			Parse(string(hoisted))
		if err != nil {
			return nil, fmt.Errorf("parsing template in %q: %w", filename, err)
		}
		for _, t := range tpl.Templates() {
			escapeActions(t.Root)
		}
		tpls[item.Name] = tpl
	}

	if len(tpls) == 0 {
		return nil, fmt.Errorf("template %q has no content part", filename)
	}

	return OfficeTpl{
		name:     filepath.Base(filename),
		cfg:      cfg,
		src:      src,
		tpls:     tpls,
		replaced: replaced,
		dropped:  dropped,
	}, nil
}

func (tpl OfficeTpl) Name() string { return tpl.name }
func (tpl OfficeTpl) Type() string { return tpl.cfg.mimeType }
func (tpl OfficeTpl) Ext() string  { return filepath.Ext(tpl.name) }

func (tpl OfficeTpl) Render(dst io.Writer, data any, funcs template.FuncMap) error {
	// The parsed templates are shared/cached across renders. Per-render funcs
	// must be applied to clones so concurrent renders don't mutate them.
	render := tpl.tpls
	if funcs != nil {
		render = make(map[string]*template.Template, len(tpl.tpls))
		for name, t := range tpl.tpls {
			clone, err := t.Clone()
			if err != nil {
				return fmt.Errorf("cloning template %q: %w", tpl.name, err)
			}
			render[name] = clone.Funcs(funcs)
		}
	}

	return processZip(bytes.NewReader(tpl.src), int64(len(tpl.src)), dst, tpl.dropped, func(header *zip.FileHeader, r io.Reader, w io.Writer) error {
		if t, ok := render[header.Name]; ok {
			if tpl.cfg.finish == nil {
				if err := t.Execute(w, data); err != nil {
					return fmt.Errorf("rendering %q: %w", tpl.name, err)
				}
				return nil
			}

			var buf bytes.Buffer
			if err := t.Execute(&buf, data); err != nil {
				return fmt.Errorf("rendering %q: %w", tpl.name, err)
			}
			out, err := tpl.cfg.finish(buf.Bytes())
			if err != nil {
				return fmt.Errorf("rendering %q: %w", tpl.name, err)
			}
			_, err = w.Write(out)
			return err
		}

		if b, ok := tpl.replaced[header.Name]; ok {
			_, err := w.Write(b)
			return err
		}

		_, err := io.Copy(w, r)
		return err
	})
}

// --- XLSX / ODS ----------------------------------------------------------------

var (
	numberRe      = regexp.MustCompile(`^[+-]?(\d+\.?\d*|\.\d+)([eE][+-]?\d+)?$`)
	rowRefRe      = regexp.MustCompile(`\sr=(?:"[^"]*"|'[^']*')`)
	sharedTypeRe  = regexp.MustCompile(`(\st=)(?:"s"|'s')`)
	inlineTypeRe  = regexp.MustCompile(`(\st=)(?:"inlineStr"|'inlineStr')`)
	relationRe    = regexp.MustCompile(`<(?:Relationship|Override)\b[^>]*/>`)
	sharedStrings = "xl/sharedStrings.xml"
	calcChain     = "xl/calcChain.xml"
	workbookRels  = "xl/_rels/workbook.xml.rels"
	contentTypes  = "[Content_Types].xml"
)

func attrValue(se xml.StartElement, space, local string) string {
	for _, a := range se.Attr {
		if a.Name.Space == space && a.Name.Local == local {
			return a.Value
		}
	}
	return ""
}

func zipRead(files map[string]*zip.File, name string) ([]byte, bool, error) {
	f, ok := files[name]
	if !ok {
		return nil, false, nil
	}
	r, err := f.Open()
	if err != nil {
		return nil, false, err
	}
	defer r.Close()
	b, err := io.ReadAll(r)
	return b, true, err
}

// parseSharedStrings returns the table's strings, concatenating rich-text runs
// and skipping phonetic hints.
func parseSharedStrings(raw []byte) ([]string, error) {
	var (
		out      []string
		cur      strings.Builder
		inT      bool
		phonetic int
	)
	d := xml.NewDecoder(bytes.NewReader(raw))
	for {
		tok, err := d.Token()
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", sharedStrings, err)
		}
		switch v := tok.(type) {
		case xml.StartElement:
			switch v.Name.Local {
			case "si":
				cur.Reset()
			case "rPh":
				phonetic++
			case "t":
				inT = true
			}
		case xml.EndElement:
			switch v.Name.Local {
			case "si":
				out = append(out, cur.String())
			case "rPh":
				phonetic--
			case "t":
				inT = false
			}
		case xml.CharData:
			if inT && phonetic == 0 {
				cur.Write(v)
			}
		}
	}
}

var textEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

// prepareXlsx inlines shared strings, strips row/cell references and the
// dimension from every worksheet, and drops the shared strings and the
// calculation chain together with their relationships and content types.
func prepareXlsx(zr *zip.Reader) (map[string][]byte, map[string]bool, error) {
	files := map[string]*zip.File{}
	for _, f := range zr.File {
		files[f.Name] = f
	}

	replaced := map[string][]byte{}
	dropped := map[string]bool{}

	var table []string
	ssRaw, hasSS, err := zipRead(files, sharedStrings)
	if err != nil {
		return nil, nil, err
	}
	if hasSS {
		if table, err = parseSharedStrings(ssRaw); err != nil {
			return nil, nil, err
		}
		dropped[sharedStrings] = true
	}
	if _, ok := files[calcChain]; ok {
		dropped[calcChain] = true
	}

	for _, name := range []string{workbookRels, contentTypes} {
		raw, ok, err := zipRead(files, name)
		if err != nil {
			return nil, nil, err
		}
		if !ok {
			if hasSS && name == workbookRels {
				return nil, nil, fmt.Errorf("shared strings without %s", workbookRels)
			}
			continue
		}
		filtered := relationRe.ReplaceAllStringFunc(string(raw), func(el string) string {
			if strings.Contains(el, "sharedStrings") || strings.Contains(el, "calcChain") {
				return ""
			}
			return el
		})
		if filtered != string(raw) {
			replaced[name] = []byte(filtered)
		}
	}

	for _, f := range zr.File {
		if ok, _ := path.Match(xlsxSheets, f.Name); !ok {
			continue
		}
		raw, _, err := zipRead(files, f.Name)
		if err != nil {
			return nil, nil, err
		}
		out, err := rewriteSheet(f.Name, raw, table)
		if err != nil {
			return nil, nil, err
		}
		replaced[f.Name] = out
	}

	return replaced, dropped, nil
}

func rewriteSheet(name string, raw []byte, table []string) ([]byte, error) {
	var (
		edits    []edit
		shared   bool // inside a t="s" cell
		inV      bool
		vStart   int
		idx      strings.Builder
		dimStart int
	)
	add := func(s span, text string) { edits = append(edits, edit{src: s, text: text, seq: len(edits)}) }

	d := xml.NewDecoder(bytes.NewReader(raw))
	for {
		start := int(d.InputOffset())
		tok, err := d.RawToken()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		end := int(d.InputOffset())

		switch v := tok.(type) {
		case xml.StartElement:
			switch v.Name.Local {
			case "row":
				add(span{start, end}, rowRefRe.ReplaceAllString(string(raw[start:end]), ""))
			case "c":
				tag := rowRefRe.ReplaceAllString(string(raw[start:end]), "")
				if attrValue(v, "", "t") == "s" {
					shared = true
					tag = sharedTypeRe.ReplaceAllString(tag, `${1}"inlineStr"`)
				}
				add(span{start, end}, tag)
			case "v":
				if shared {
					inV, vStart = true, start
					idx.Reset()
				}
			case "dimension":
				dimStart = start
			}
		case xml.CharData:
			if inV {
				idx.Write(v)
			}
		case xml.EndElement:
			switch v.Name.Local {
			case "v":
				if !inV {
					break
				}
				inV = false
				i, err := strconv.Atoi(strings.TrimSpace(idx.String()))
				if err != nil {
					return nil, fmt.Errorf("%s: shared string index %q is not an integer", name, idx.String())
				}
				if i < 0 || i >= len(table) {
					return nil, fmt.Errorf("%s: shared string index %d out of range for table of %d entries", name, i, len(table))
				}
				add(span{vStart, end}, `<is><t xml:space="preserve">`+textEscaper.Replace(table[i])+`</t></is>`)
			case "c":
				shared = false
			case "dimension":
				add(span{dimStart, end}, "")
			}
		}
	}

	return applyEdits(raw, edits)
}

// retypeXlsx turns rendered inline strings that hold a number or a boolean into
// numeric and boolean cells. The style attribute is kept.
func retypeXlsx(raw []byte) ([]byte, error) {
	var (
		edits     []edit
		inCell    bool
		cellStart int
		tagEnd    int
		text      strings.Builder
	)

	d := xml.NewDecoder(bytes.NewReader(raw))
	for {
		start := int(d.InputOffset())
		tok, err := d.RawToken()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		end := int(d.InputOffset())

		switch v := tok.(type) {
		case xml.StartElement:
			if v.Name.Local == "c" && attrValue(v, "", "t") == "inlineStr" {
				inCell, cellStart, tagEnd = true, start, end
				text.Reset()
			}
		case xml.CharData:
			if inCell {
				text.Write(v)
			}
		case xml.EndElement:
			if v.Name.Local != "c" || !inCell {
				break
			}
			inCell = false
			s := text.String()
			var typ, val string
			switch {
			case numberRe.MatchString(s):
				typ, val = "n", s
			case s == "true":
				typ, val = "b", "1"
			case s == "false":
				typ, val = "b", "0"
			default:
				continue
			}
			tag := inlineTypeRe.ReplaceAllString(string(raw[cellStart:tagEnd]), `${1}"`+typ+`"`)
			edits = append(edits, edit{src: span{cellStart, end}, text: tag + "<v>" + val + "</v></c>", seq: len(edits)})
		}
	}

	return applyEdits(raw, edits)
}

// retypeOds turns rendered string cells that hold a number into float cells.
func retypeOds(raw []byte) ([]byte, error) {
	var (
		edits     []edit
		inCell    bool
		inP       bool
		paras     int
		others    int
		cellStart int
		tagEnd    int
		text      strings.Builder
	)

	d := xml.NewDecoder(bytes.NewReader(raw))
	for {
		start := int(d.InputOffset())
		tok, err := d.RawToken()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		end := int(d.InputOffset())

		switch v := tok.(type) {
		case xml.StartElement:
			switch {
			case v.Name.Space == "table" && v.Name.Local == "table-cell" && attrValue(v, "office", "value-type") == "string":
				inCell, inP, paras, others = true, false, 0, 0
				cellStart, tagEnd = start, end
				text.Reset()
			case !inCell:
			case v.Name.Space == "text" && v.Name.Local == "p" && !inP:
				inP = true
				paras++
			default:
				others++
			}
		case xml.CharData:
			if inCell && inP {
				text.Write(v)
			}
		case xml.EndElement:
			switch {
			case !inCell:
			case v.Name.Space == "text" && v.Name.Local == "p":
				inP = false
			case v.Name.Space == "table" && v.Name.Local == "table-cell":
				inCell = false
				s := text.String()
				if paras != 1 || others != 0 || !numberRe.MatchString(s) {
					continue
				}
				tag := raw[cellStart:tagEnd]
				tag = bytes.Replace(tag, []byte(`office:value-type="string"`), []byte(`office:value-type="float"`), 1)
				tag = bytes.Replace(tag, []byte(`calcext:value-type="string"`), []byte(`calcext:value-type="float"`), 1)
				tag = append(tag[:len(tag)-1:len(tag)-1], []byte(` office:value="`+s+`">`)...)
				edits = append(edits, edit{src: span{cellStart, end}, text: string(tag) + string(raw[start:end]), seq: len(edits)})
			}
		}
	}

	return applyEdits(raw, edits)
}
