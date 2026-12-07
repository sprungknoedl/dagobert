package doct

import (
	"archive/zip"
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- helpers -----------------------------------------------------------------

func buildZip(t *testing.T, files map[string]string) (io.ReaderAt, int64) {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range files {
		w, err := zw.Create(name)
		require.NoError(t, err)
		_, err = io.WriteString(w, content)
		require.NoError(t, err)
	}
	require.NoError(t, zw.Close())
	b := buf.Bytes()
	return bytes.NewReader(b), int64(len(b))
}

func readFromZip(t *testing.T, data []byte, name string) string {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	require.NoError(t, err)
	for _, f := range zr.File {
		if f.Name != name {
			continue
		}
		rc, err := f.Open()
		require.NoError(t, err)
		defer rc.Close()
		b, err := io.ReadAll(rc)
		require.NoError(t, err)
		return string(b)
	}
	t.Fatalf("file %q not found in zip", name)
	return ""
}

func writeTempOffice(t *testing.T, ext, contentFile, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test"+ext)
	f, err := os.Create(path)
	require.NoError(t, err)
	defer f.Close()
	zw := zip.NewWriter(f)
	w, err := zw.Create(contentFile)
	require.NoError(t, err)
	_, err = io.WriteString(w, content)
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	return path
}

func writeTempDocx(t *testing.T, content string) string {
	return writeTempOffice(t, ".docx", "word/document.xml", content)
}

func writeTempOdt(t *testing.T, content string) string {
	return writeTempOffice(t, ".odt", "content.xml", content)
}

// --- xmlEscape ---------------------------------------------------------------

func TestXmlEscape(t *testing.T) {
	cases := []struct {
		name, in, want string
	}{
		{"empty", "", ""},
		{"passthrough", "hello", "hello"},
		{"less-than", "<tag>", "&lt;tag&gt;"},
		{"ampersand", "a & b", "a &amp; b"},
		{"double-quote", `"quoted"`, "&#34;quoted&#34;"},
		{"combined", `<a href="x">`, "&lt;a href=&#34;x&#34;&gt;"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := xmlEscape(c.in)
			require.NoError(t, err)
			assert.Equal(t, c.want, got)
		})
	}
}

func TestXmlEscapeNonString(t *testing.T) {
	got, err := xmlEscape(42)
	require.NoError(t, err)
	assert.Equal(t, "42", got)
}

// TestEscapeActions checks that every printed value is escaped exactly once,
// in nested branches and defined templates, and that assignments are not.
func TestEscapeActions(t *testing.T) {
	path := writeTempDocx(t, `<w:document><w:t>`+
		`{{ define "x" }}{{ . }}{{ end }}`+
		`{{ $v := .A }}{{ $v }}|`+
		`{{ if .A }}{{ .A }}{{ else }}no{{ end }}|`+
		`{{ range .L }}{{ . }}{{ else }}empty{{ end }}|`+
		`{{ with .A }}{{ . }}{{ end }}|`+
		`{{ template "x" .A }}|`+
		`{{ len .L }}`+
		`</w:t></w:document>`)
	out := renderZip(t, path, map[string]any{"A": "a&b", "L": []string{"<1>"}})
	assert.Contains(t, readFromZip(t, out, "word/document.xml"),
		"a&amp;b|a&amp;b|&lt;1&gt;|a&amp;b|a&amp;b|1")

	_, err := Load(writeTempDocx(t, `<w:t>{{ .A | xml }}</w:t>`))
	assert.ErrorContains(t, err, `function "xml" not defined`)
}

// --- processZip --------------------------------------------------------------

func TestProcessZip(t *testing.T) {
	t.Run("copies all files", func(t *testing.T) {
		src, size := buildZip(t, map[string]string{
			"a.xml": "content a",
			"b.xml": "content b",
		})

		var dst bytes.Buffer
		err := processZip(src, size, &dst, nil, func(_ *zip.FileHeader, r io.Reader, w io.Writer) error {
			_, err := io.Copy(w, r)
			return err
		})
		require.NoError(t, err)

		assert.Equal(t, "content a", readFromZip(t, dst.Bytes(), "a.xml"))
		assert.Equal(t, "content b", readFromZip(t, dst.Bytes(), "b.xml"))
	})

	t.Run("processor can transform content", func(t *testing.T) {
		src, size := buildZip(t, map[string]string{
			"content.xml": "hello",
			"meta.xml":    "meta",
		})

		var dst bytes.Buffer
		err := processZip(src, size, &dst, nil, func(hdr *zip.FileHeader, r io.Reader, w io.Writer) error {
			if hdr.Name == "content.xml" {
				_, err := io.WriteString(w, "world")
				return err
			}
			_, err := io.Copy(w, r)
			return err
		})
		require.NoError(t, err)

		assert.Equal(t, "world", readFromZip(t, dst.Bytes(), "content.xml"))
		assert.Equal(t, "meta", readFromZip(t, dst.Bytes(), "meta.xml"))
	})

	t.Run("output has deterministic timestamps", func(t *testing.T) {
		src, size := buildZip(t, map[string]string{"a.xml": "x", "b.xml": "y"})

		var dst bytes.Buffer
		err := processZip(src, size, &dst, nil, func(_ *zip.FileHeader, r io.Reader, w io.Writer) error {
			_, err := io.Copy(w, r)
			return err
		})
		require.NoError(t, err)

		zr, err := zip.NewReader(bytes.NewReader(dst.Bytes()), int64(dst.Len()))
		require.NoError(t, err)
		for _, f := range zr.File {
			assert.Equal(t, int64(0), f.Modified.Unix(), "file %s timestamp", f.Name)
		}
	})

	t.Run("processor error propagates", func(t *testing.T) {
		src, size := buildZip(t, map[string]string{"a.xml": "x"})
		sentinel := errors.New("processor failed")

		var dst bytes.Buffer
		err := processZip(src, size, &dst, nil, func(_ *zip.FileHeader, _ io.Reader, _ io.Writer) error {
			return sentinel
		})
		assert.ErrorIs(t, err, sentinel)
	})
}

// --- OfficeTpl (MS / docx) ---------------------------------------------------

func TestOfficeTplMetadataMs(t *testing.T) {
	path := writeTempDocx(t, `<w:document><w:body><w:p><w:r><w:t>hello</w:t></w:r></w:p></w:body></w:document>`)
	tpl, err := Load(path)
	require.NoError(t, err)

	assert.Equal(t, "test.docx", tpl.Name())
	assert.Equal(t, "application/vnd.openxmlformats-officedocument.wordprocessingml.document", tpl.Type())
	assert.Equal(t, ".docx", tpl.Ext())
}

func TestRenderMs(t *testing.T) {
	t.Run("substitutes template data", func(t *testing.T) {
		path := writeTempDocx(t, `<w:document><w:body><w:p><w:r><w:t>{{.Name}}</w:t></w:r></w:p></w:body></w:document>`)
		tpl, err := Load(path)
		require.NoError(t, err)

		var out bytes.Buffer
		require.NoError(t, tpl.Render(&out, map[string]any{"Name": "Acme Inc"}, nil))

		assert.Contains(t, readFromZip(t, out.Bytes(), "word/document.xml"), "Acme Inc")
	})

	t.Run("escapes special characters", func(t *testing.T) {
		path := writeTempDocx(t, `<w:document>{{.Name}}</w:document>`)
		tpl, err := Load(path)
		require.NoError(t, err)

		var out bytes.Buffer
		require.NoError(t, tpl.Render(&out, map[string]any{"Name": "<Acme & Co>"}, nil))

		assert.Contains(t, readFromZip(t, out.Bytes(), "word/document.xml"), "&lt;Acme &amp; Co&gt;")
	})

	t.Run("non-content files are copied unchanged", func(t *testing.T) {
		// Build a docx with an extra file alongside the content file
		path := filepath.Join(t.TempDir(), "multi.docx")
		f, err := os.Create(path)
		require.NoError(t, err)
		zw := zip.NewWriter(f)
		for name, body := range map[string]string{
			"word/document.xml": `{{.Name}}`,
			"word/styles.xml":   `<styles>static</styles>`,
		} {
			w, err := zw.Create(name)
			require.NoError(t, err)
			_, err = io.WriteString(w, body)
			require.NoError(t, err)
		}
		require.NoError(t, zw.Close())
		require.NoError(t, f.Close())

		tpl, err := Load(path)
		require.NoError(t, err)

		var out bytes.Buffer
		require.NoError(t, tpl.Render(&out, map[string]any{"Name": "X"}, nil))

		assert.Equal(t, "<styles>static</styles>", readFromZip(t, out.Bytes(), "word/styles.xml"))
	})

	t.Run("missing key returns error", func(t *testing.T) {
		path := writeTempDocx(t, `<w:document>{{.Missing}}</w:document>`)
		tpl, err := Load(path)
		require.NoError(t, err)

		var out bytes.Buffer
		assert.Error(t, tpl.Render(&out, map[string]any{}, nil))
	})
}

func TestLoadDocx(t *testing.T) {
	t.Run("missing file", func(t *testing.T) {
		_, err := Load("/nonexistent/path/file.docx")
		assert.Error(t, err)
	})

	t.Run("invalid Go template syntax", func(t *testing.T) {
		path := writeTempDocx(t, `<w:document>{{invalid }</w:document>`)
		_, err := Load(path)
		assert.Error(t, err)
	})

	t.Run("marker spanning asymmetric structures", func(t *testing.T) {
		// A marker accidentally reaching into a hyperlink swallows tags whose
		// removal unbalances the tree; the well-formedness check must reject
		// the template at load time instead of producing corrupt documents.
		path := writeTempDocx(t, `<w:document><w:p>`+
			`<w:r><w:t>{{ .A</w:t></w:r>`+
			`<w:hyperlink><w:r><w:t>b }}</w:t></w:r></w:hyperlink>`+
			`</w:p></w:document>`)
		_, err := Load(path)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid XML")
	})

	t.Run("legacy tr marker gets migration hint", func(t *testing.T) {
		path := writeTempDocx(t, `<w:document><w:p><w:t>{{tr range .X }}</w:t></w:p></w:document>`)
		_, err := Load(path)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "legacy")
	})
}

// --- end to end: dedicated marker rows ----------------------------------------

func TestRenderLoop(t *testing.T) {
	path := writeTempDocx(t, `<w:document><w:body><w:tbl>`+
		`<w:tr><w:tc><w:p><w:r><w:t>Name</w:t></w:r></w:p></w:tc></w:tr>`+
		`<w:tr><w:tc><w:p><w:r><w:t>{{ range .Assets }}</w:t></w:r></w:p></w:tc></w:tr>`+
		`<w:tr><w:tc><w:p><w:r><w:t>{{ .Name }}</w:t></w:r></w:p></w:tc></w:tr>`+
		`<w:tr><w:tc><w:p><w:r><w:t>{{ end }}</w:t></w:r></w:p></w:tc></w:tr>`+
		`</w:tbl></w:body></w:document>`)

	tpl, err := Load(path)
	require.NoError(t, err)

	var out bytes.Buffer
	require.NoError(t, tpl.Render(&out, map[string]any{
		"Assets": []map[string]string{{"Name": "a1"}, {"Name": "a2"}, {"Name": "a3"}},
	}, nil))

	content := readFromZip(t, out.Bytes(), "word/document.xml")
	assert.NoError(t, validateXML([]byte(content)), "rendered XML must be well-formed")
	// one header row + one row per asset, no leftover marker rows
	assert.Equal(t, 4, strings.Count(content, "<w:tr>"))
	for _, name := range []string{"a1", "a2", "a3"} {
		assert.Contains(t, content, name)
	}
	assert.NotContains(t, content, "{{")
}

// --- shipped templates ---------------------------------------------------------

func TestLoadShippedTemplates(t *testing.T) {
	for _, path := range []string{
		"../../docs/examples/Demo Word Report.docx",
		"../../docs/examples/Demo Writer Report.odt",
		"../../docs/examples/Demo Calc Report.ods",
		"../../docs/examples/Demo Excel Report.xlsx",
		"../../docs/examples/Demo PowerPoint Report.pptx",
		"../../docs/examples/Demo Impress Report.odp",
	} {
		t.Run(filepath.Base(path), func(t *testing.T) {
			if _, err := os.Stat(path); err != nil {
				t.Skipf("template not present: %v", err)
			}
			_, err := Load(path)
			assert.NoError(t, err)
		})
	}
}

// --- OfficeTpl (Libre / odt) -------------------------------------------------

func TestOfficeTplMetadataLibre(t *testing.T) {
	path := writeTempOdt(t, `<office:document-content><text:p>hello</text:p></office:document-content>`)
	tpl, err := Load(path)
	require.NoError(t, err)

	assert.Equal(t, "test.odt", tpl.Name())
	assert.Equal(t, "application/vnd.oasis.opendocument.text", tpl.Type())
	assert.Equal(t, ".odt", tpl.Ext())
}

func TestRenderLibre(t *testing.T) {
	t.Run("substitutes template data", func(t *testing.T) {
		path := writeTempOdt(t, `<office:document-content><text:p>{{.Name}}</text:p></office:document-content>`)
		tpl, err := Load(path)
		require.NoError(t, err)

		var out bytes.Buffer
		require.NoError(t, tpl.Render(&out, map[string]any{"Name": "Acme Inc"}, nil))

		assert.Contains(t, readFromZip(t, out.Bytes(), "content.xml"), "Acme Inc")
	})

	t.Run("missing key returns error", func(t *testing.T) {
		path := writeTempOdt(t, `<office:document-content>{{.Missing}}</office:document-content>`)
		tpl, err := Load(path)
		require.NoError(t, err)

		var out bytes.Buffer
		assert.Error(t, tpl.Render(&out, map[string]any{}, nil))
	})
}

func TestLoadOdt(t *testing.T) {
	t.Run("missing file", func(t *testing.T) {
		_, err := Load("/nonexistent/path/file.odt")
		assert.Error(t, err)
	})

	t.Run("invalid Go template syntax", func(t *testing.T) {
		path := writeTempOdt(t, `<office:document-content>{{invalid }</office:document-content>`)
		_, err := Load(path)
		assert.Error(t, err)
	})
}

// --- XLSX / ODS ----------------------------------------------------------------

func writeZip(t *testing.T, name string, files map[string]string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	r, size := buildZip(t, files)
	b := make([]byte, size)
	_, err := r.ReadAt(b, 0)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, b, 0o600))
	return path
}

func renderZip(t *testing.T, path string, data any) []byte {
	t.Helper()
	tpl, err := Load(path)
	require.NoError(t, err)
	var buf bytes.Buffer
	require.NoError(t, tpl.Render(&buf, data, nil))
	return buf.Bytes()
}

const xlsxRels = `<Relationships><Relationship Id="rId1" Type="x/worksheet" Target="worksheets/sheet1.xml"/>` +
	`<Relationship Id="rId2" Type="x/sharedStrings" Target="sharedStrings.xml"/>` +
	`<Relationship Id="rId3" Type="x/calcChain" Target="calcChain.xml"/></Relationships>`
const xlsxTypes = `<Types><Override PartName="/xl/worksheets/sheet1.xml" ContentType="a"/>` +
	`<Override PartName="/xl/sharedStrings.xml" ContentType="b"/><Override PartName="/xl/calcChain.xml" ContentType="c"/></Types>`

func xlsxFiles(sheet1, sst string) map[string]string {
	return map[string]string{
		"xl/worksheets/sheet1.xml":   sheet1,
		"xl/sharedStrings.xml":       sst,
		"xl/calcChain.xml":           `<calcChain/>`,
		"xl/_rels/workbook.xml.rels": xlsxRels,
		"[Content_Types].xml":        xlsxTypes,
	}
}

func TestRenderXlsx(t *testing.T) {
	sst := `<sst><si><r><t>{{ .Case.</t></r><r><t>Name }}</t></r></si><si><t>{{ range .Items }}</t></si><si><t>{{ .V }}</t></si><si><t>{{ end }}</t></si></sst>`
	sheet := `<worksheet><dimension ref="A1:C2"/><sheetData>` +
		`<row r="1"><c r="A1" s="3" t="s"><v>0</v></c></row>` +
		`<row r="2"><c r="A2" t="s"><v>1</v></c><c r="B2" s="4" t="s"><v>2</v></c><c r="C2" t="s"><v>3</v></c></row>` +
		`</sheetData></worksheet>`
	path := writeZip(t, "r.xlsx", xlsxFiles(sheet, sst))
	out := renderZip(t, path, map[string]any{
		"Case":  map[string]any{"Name": "Acme"},
		"Items": []map[string]any{{"V": "42"}, {"V": "3.5"}, {"V": "true"}, {"V": "abc"}},
	})

	got := readFromZip(t, out, "xl/worksheets/sheet1.xml")
	assert.Contains(t, got, `<c s="3" t="inlineStr"><is><t xml:space="preserve">Acme</t></is></c>`)
	assert.Equal(t, 5, strings.Count(got, "<row"))
	assert.NotContains(t, got, ` r="`)
	assert.NotContains(t, got, "dimension")
	assert.Contains(t, got, `<c s="4" t="n"><v>42</v></c>`)
	assert.Contains(t, got, `<c s="4" t="n"><v>3.5</v></c>`)
	assert.Contains(t, got, `<c s="4" t="b"><v>1</v></c>`)
	assert.Contains(t, got, `<c s="4" t="inlineStr"><is><t xml:space="preserve">abc</t></is></c>`)

	zr, err := zip.NewReader(bytes.NewReader(out), int64(len(out)))
	require.NoError(t, err)
	for _, f := range zr.File {
		assert.NotEqual(t, "xl/sharedStrings.xml", f.Name)
		assert.NotEqual(t, "xl/calcChain.xml", f.Name)
	}
	for _, name := range []string{"xl/_rels/workbook.xml.rels", "[Content_Types].xml"} {
		part := readFromZip(t, out, name)
		assert.NotContains(t, part, "sharedStrings")
		assert.NotContains(t, part, "calcChain")
		assert.Contains(t, part, "sheet1.xml")
	}
}

func TestRenderXlsxMultiSheetNoCalcChain(t *testing.T) {
	files := xlsxFiles(
		`<worksheet><sheetData><row r="1"><c r="A1" t="s"><v>0</v></c></row></sheetData></worksheet>`,
		`<sst><si><t>{{ .A }}</t></si></sst>`)
	delete(files, "xl/calcChain.xml")
	files["xl/worksheets/sheet2.xml"] = `<worksheet><sheetData><row><c t="inlineStr"><is><t>{{ .B }}</t></is></c></row></sheetData></worksheet>`
	out := renderZip(t, writeZip(t, "m.xlsx", files), map[string]any{"A": "one", "B": "two"})
	assert.Contains(t, readFromZip(t, out, "xl/worksheets/sheet1.xml"), ">one<")
	assert.Contains(t, readFromZip(t, out, "xl/worksheets/sheet2.xml"), ">two<")
}

func TestLoadXlsxErrors(t *testing.T) {
	sst := `<sst><si><t>a</t></si><si><t>b</t></si><si><t>c</t></si></sst>`
	sheet := func(idx string) string {
		return `<worksheet><sheetData><row><c t="s"><v>` + idx + `</v></c></row></sheetData></worksheet>`
	}

	_, err := Load(writeZip(t, "a.xlsx", xlsxFiles(sheet("9"), sst)))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "9")
	assert.Contains(t, err.Error(), "3 entries")

	_, err = Load(writeZip(t, "b.xlsx", xlsxFiles(sheet("x"), sst)))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "sheet1.xml")

	files := xlsxFiles(sheet("0"), sst)
	delete(files, "xl/_rels/workbook.xml.rels")
	_, err = Load(writeZip(t, "c.xlsx", files))
	require.Error(t, err)

	_, err = Load(writeZip(t, "d.xlsx", map[string]string{"foo.xml": "<a/>"}))
	require.ErrorContains(t, err, "no content part")
}

func TestRenderOdsRetype(t *testing.T) {
	content := `<office:document-content><table:table><table:table-row>` +
		`<table:table-cell office:value-type="string" calcext:value-type="string"><text:p>{{ .A }}</text:p></table:table-cell>` +
		`<table:table-cell office:value-type="string"><text:p>{{ .B }}</text:p></table:table-cell>` +
		`</table:table-row></table:table></office:document-content>`
	out := renderZip(t, writeTempOffice(t, ".ods", "content.xml", content), map[string]any{"A": "42", "B": "abc"})
	got := readFromZip(t, out, "content.xml")
	assert.Contains(t, got, `office:value-type="float" calcext:value-type="float" office:value="42"></table:table-cell>`)
	assert.Contains(t, got, `<text:p>abc</text:p>`)
	assert.NotContains(t, got, "<text:p>42")
}

func TestRenderPptx(t *testing.T) {
	slide := func(body string) string {
		return `<p:sld><a:p><a:r><a:t>` + body + `</a:t></a:r></a:p></p:sld>`
	}
	files := map[string]string{
		"[Content_Types].xml":               `<Types/>`,
		"ppt/slides/slide1.xml":             slide(`{{ .Case.Name }}`),
		"ppt/slides/slide2.xml":             `<p:sld><a:tbl><a:tr><a:tc><a:p><a:r><a:t>Name</a:t></a:r></a:p></a:tc></a:tr><a:tr><a:tc><a:p><a:r><a:t>{{ range .Assets }}</a:t></a:r></a:p></a:tc></a:tr><a:tr><a:tc><a:p><a:r><a:t>{{ .Name }}</a:t></a:r></a:p></a:tc></a:tr><a:tr><a:tc><a:p><a:r><a:t>{{ end }}</a:t></a:r></a:p></a:tc></a:tr></a:tbl></p:sld>`,
		"ppt/notesSlides/notesSlide1.xml":   slide(`Notes {{ .Case.Name }}`),
		"ppt/slides/_rels/slide1.xml.rels":  `<Relationships>{{ .Raw }}</Relationships>`,
		"ppt/slideLayouts/slideLayout1.xml": `<p:sldLayout>{{ .Raw }}</p:sldLayout>`,
	}
	out := renderZip(t, writeZip(t, "d.pptx", files), map[string]any{
		"Case":   map[string]any{"Name": "Acme"},
		"Assets": []map[string]any{{"Name": "a1"}, {"Name": "a2"}},
	})

	assert.Contains(t, readFromZip(t, out, "ppt/slides/slide1.xml"), "Acme")
	assert.Contains(t, readFromZip(t, out, "ppt/notesSlides/notesSlide1.xml"), "Notes Acme")
	s2 := readFromZip(t, out, "ppt/slides/slide2.xml")
	assert.Equal(t, 3, strings.Count(s2, "<a:tr>"))
	for _, name := range []string{"ppt/slides/slide1.xml", "ppt/slides/slide2.xml", "ppt/notesSlides/notesSlide1.xml"} {
		part := readFromZip(t, out, name)
		assert.NotContains(t, part, "{{")
		assert.NoError(t, validateXML([]byte(part)))
	}
	for _, name := range []string{"ppt/slides/_rels/slide1.xml.rels", "ppt/slideLayouts/slideLayout1.xml"} {
		assert.Equal(t, files[name], readFromZip(t, out, name))
	}
}

func TestOfficeTplMetadata(t *testing.T) {
	for ext, mime := range map[string]string{
		".pptx": "application/vnd.openxmlformats-officedocument.presentationml.presentation",
		".odp":  "application/vnd.oasis.opendocument.presentation",
		".ods":  "application/vnd.oasis.opendocument.spreadsheet",
	} {
		file := "content.xml"
		if ext == ".pptx" {
			file = "ppt/slides/slide1.xml"
		}
		tpl, err := Load(writeTempOffice(t, ext, file, `<a/>`))
		require.NoError(t, err)
		assert.Equal(t, mime, tpl.Type())
		assert.Equal(t, ext, tpl.Ext())
	}
}

func TestLoadUnsupported(t *testing.T) {
	_, err := Load(writeTempOffice(t, ".txt", "content.xml", `<a/>`))
	require.ErrorContains(t, err, "unsupported")
	_, err = Load(writeTempOffice(t, ".pptx", "foo.xml", `<a/>`))
	require.ErrorContains(t, err, "no content part")
}
