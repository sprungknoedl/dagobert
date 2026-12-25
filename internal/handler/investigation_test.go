package handler

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sprungknoedl/dagobert/internal/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// invApp is a testApp with every investigation value renamed, so no test can
// depend on an initial value. Case A holds one record of each linkable type and
// case B one asset and one entry.
type invApp struct {
	*testApp
}

func newInvApp(t *testing.T) invApp {
	t.Helper()
	app := newTestApp(t)

	lists, err := app.db.ListValueLists()
	require.NoError(t, err)
	for _, list := range [][]model.ValueListItem{lists.InvestigationKinds, lists.InvestigationPriorities, lists.InvestigationConfidences, lists.InvestigationOutcomes} {
		require.NotEmpty(t, list)
		for _, item := range list {
			item.Name = "x-" + item.Name
			require.NoError(t, app.db.SaveEnum(item))
		}
	}

	require.NoError(t, app.db.SaveAsset("A", model.Asset{ID: "as1", Name: "DC01", Type: "Other", Status: "Compromised"}))
	require.NoError(t, app.db.SaveEvent("A", model.Event{ID: "ev1", Type: "Other", Event: "lateral movement"}, false))
	require.NoError(t, app.db.SaveIndicator("A", model.Indicator{ID: "in1", Type: "IP", Value: "192.0.2.1"}, false))
	require.NoError(t, app.db.SaveMalware("A", model.Malware{ID: "mw1", Path: "evil.exe", Hash: "abc"}))
	require.NoError(t, app.db.SaveEvidence("A", model.Evidence{ID: "ed1", Name: "disk.raw", Type: "Other"}))
	require.NoError(t, app.db.SaveAsset("B", model.Asset{ID: "asB", Name: "other", Type: "Other", Status: "Compromised"}))
	require.NoError(t, app.db.SaveInvestigationEntry("B", model.InvestigationEntry{ID: "enB", Kind: "x-Question", Title: "foreign"}))
	return invApp{app}
}

var invRefs = []string{"assets/as1", "events/ev1", "evidences/ed1", "indicators/in1", "malware/mw1"}

// json sends a JSON request as uid and returns status and body.
func (app invApp) json(t *testing.T, uid, method, path string, body any) (int, string) {
	t.Helper()
	b, err := json.Marshal(body)
	require.NoError(t, err)
	header := http.Header{"Accept": {"application/json"}, "Cookie": {app.cookie(t, uid).String()}}
	contentType := ""
	if body != nil {
		contentType = "application/json"
	}
	return app.do(t, method, path, contentType, string(b), header)
}

// entry saves an entry of case A, which must succeed.
func (app invApp) entry(t *testing.T, e model.InvestigationEntry) {
	t.Helper()
	if e.Kind == "" {
		e.Kind = "x-Question"
	}
	require.NoError(t, app.db.SaveInvestigationEntry("A", e))
}

func (app invApp) get(t *testing.T, id string) model.InvestigationEntry {
	t.Helper()
	e, err := app.db.GetInvestigationEntry("A", id)
	require.NoError(t, err)
	return e
}

func TestInvestigationValidation(t *testing.T) {
	app := newInvApp(t)
	app.entry(t, model.InvestigationEntry{ID: "top", Title: "top"})
	app.entry(t, model.InvestigationEntry{ID: "child", Title: "child", ParentID: new("top")})
	app.entry(t, model.InvestigationEntry{ID: "free", Title: "free"})
	app.entry(t, model.InvestigationEntry{ID: "answered", Title: "answered", Answer: "yes"})

	post := func(id string, body map[string]any) int {
		code, _ := app.json(t, "user", http.MethodPost, "/cases/A/investigation/"+id, body)
		return code
	}
	valid := map[string]any{"Title": "t", "Kind": "x-Lead"}
	assert.Equal(t, http.StatusCreated, post("new", valid))
	assert.Equal(t, http.StatusUnprocessableEntity, post("new", map[string]any{"Title": "t"}))
	assert.Equal(t, http.StatusUnprocessableEntity, post("new", map[string]any{"Kind": "x-Lead"}))

	outcome := map[string]any{"Title": "t", "Kind": "x-Lead", "Outcome": "x-Dropped"}
	assert.Equal(t, http.StatusUnprocessableEntity, post("new", outcome))
	outcome["Answer"] = "not relevant"
	assert.Equal(t, http.StatusCreated, post("new", outcome))
	assert.Equal(t, http.StatusCreated, post("answered", map[string]any{"Outcome": "x-Answered"}))

	for id, parent := range map[string]string{"free": "free", "new": "child", "answered": "enB", "top": "free"} {
		body := map[string]any{"ParentID": parent}
		if id == "new" {
			body = map[string]any{"Title": "t", "Kind": "x-Lead", "ParentID": parent}
		}
		assert.Equal(t, http.StatusUnprocessableEntity, post(id, body), "%s under %s", id, parent)
	}

	for _, body := range []map[string]any{
		{"Supports": []string{"assets/asB"}},
		{"Supports": []string{"tasks/x"}},
		{"Supports": []string{"assets/as1"}, "Context": []string{"assets/as1"}},
	} {
		assert.Equal(t, http.StatusUnprocessableEntity, post("free", body), "%v", body)
	}
}

// TestInvestigationForm covers form saves, which replace the whole entry.
func TestInvestigationForm(t *testing.T) {
	app := newInvApp(t)
	app.entry(t, model.InvestigationEntry{ID: "e", Title: "old", Outcome: "x-Answered", Answer: "y", Supports: invRefs})
	post := func(path string, form url.Values) (int, string) {
		return app.do(t, http.MethodPost, "/cases/A/"+path, "application/x-www-form-urlencoded", form.Encode(),
			http.Header{"Cookie": {app.cookie(t, "user").String()}, "X-Up-Mode": {"drawer"}})
	}

	_, page := app.do(t, http.MethodGet, "/cases/A/investigation/e", "", "", http.Header{"Cookie": {app.cookie(t, "user").String()}})
	for _, ref := range invRefs {
		assert.Contains(t, page, `name="Supports" value="`+ref+`"`)
	}

	form := url.Values{"Title": {"new"}, "Kind": {"x-Lead"}, "ParentID": {""}, "OwnerID": {""}, "Outcome": {""},
		"Contradicts": {"assets/as1", "events/ev1"}}
	code, body := post("investigation/e", form)
	require.Equal(t, http.StatusSeeOther, code, body)
	got := app.get(t, "e")
	assert.Equal(t, "", got.Outcome)
	assert.Empty(t, got.Supports)
	assert.Equal(t, []string{"assets/as1", "events/ev1"}, got.Contradicts)

	form.Set("Outcome", "x-Refuted")
	code, body = post("investigation/e", form)
	assert.Equal(t, http.StatusUnprocessableEntity, code)
	assert.Contains(t, body, "An answer is required")

}

// An open child keeps its closed parent in the open section.
func TestInvestigationList(t *testing.T) {
	app := newInvApp(t)
	closed := model.InvestigationEntry{Title: "done", Answer: "**Yes.** It was.\n\nDetails.", Outcome: "x-Answered"}
	for _, id := range []string{"en1", "en2"} {
		closed.ID = id
		app.entry(t, closed)
	}
	app.entry(t, model.InvestigationEntry{ID: "en3", Title: "child", ParentID: new("en1"), Supports: []string{"events/ev1"}, Contradicts: []string{"assets/as1"}})
	app.entry(t, model.InvestigationEntry{ID: "en4", Title: "open", Context: []string{"events/ev1"}})

	header := http.Header{"Cookie": {app.cookie(t, "user").String()}}
	code, body := app.do(t, http.MethodGet, "/cases/A/investigation/", "", "", header)
	require.Equal(t, http.StatusOK, code)
	for _, want := range []string{"Open (2)", "Closed (1)", "1 sub-entry", "Yes. It was.", ">1 for<", ">1 against<", ">1 context<", ">0 for<", "No answer yet", `<div class="font-semibold text-success">x-Answered</div>`} {
		assert.Contains(t, body, want)
	}
}

func TestInvestigationDelete(t *testing.T) {
	app := newInvApp(t)
	app.entry(t, model.InvestigationEntry{ID: "top", Title: "top"})
	app.entry(t, model.InvestigationEntry{ID: "child", Title: "child", ParentID: new("top")})
	app.entry(t, model.InvestigationEntry{ID: "linked", Title: "linked", Supports: invRefs})

	require.NoError(t, app.db.DeleteInvestigationEntry("A", "top"))
	assert.Nil(t, app.get(t, "child").ParentID)

	require.NoError(t, app.db.DeleteAsset("A", "as1"))
	require.NoError(t, app.db.DeleteEvent("A", "ev1"))
	require.NoError(t, app.db.DeleteIndicator("A", "in1"))
	require.NoError(t, app.db.DeleteMalware("A", "mw1"))
	require.NoError(t, app.db.DeleteEvidence("A", "ed1", "tester"))
	assert.Empty(t, app.get(t, "linked").Supports)
}

func TestInvestigationAdd(t *testing.T) {
	app := newInvApp(t)
	app.entry(t, model.InvestigationEntry{ID: "open", Title: "open"})

	add := func(body map[string]any) int {
		code, _ := app.json(t, "user", http.MethodPost, "/cases/A/investigation/add", body)
		return code
	}
	assert.Equal(t, http.StatusCreated, add(map[string]any{"Record": "assets/as1", "EntryID": "open"}))
	assert.Equal(t, []string{"assets/as1"}, app.get(t, "open").Context)
	assert.Equal(t, http.StatusCreated, add(map[string]any{"Record": "assets/as1", "EntryID": "open", "Stance": "supports"}))
	assert.Equal(t, []string{"assets/as1"}, app.get(t, "open").Supports)
	assert.Empty(t, app.get(t, "open").Context)

	assert.Equal(t, http.StatusCreated, add(map[string]any{"Record": "events/ev1", "Title": "fresh"}))
	list, err := app.db.ListInvestigation("A")
	require.NoError(t, err)
	require.Len(t, list, 2)
	assert.Equal(t, "x-Question", list[0].Kind)

	assert.Equal(t, http.StatusUnprocessableEntity, add(map[string]any{"Record": "assets/as1"}))
	assert.Equal(t, http.StatusUnprocessableEntity, add(map[string]any{"Record": "assets/as1", "EntryID": "open", "Title": "t"}))
	assert.Equal(t, http.StatusUnprocessableEntity, add(map[string]any{"Record": "assets/asB", "EntryID": "open"}))
	assert.Equal(t, http.StatusUnprocessableEntity, add(map[string]any{"Record": "assets/as1", "EntryID": "enB"}))

	// the drawer is closed without replacing the record list beneath it
	form := url.Values{"Record": {"malware/mw1"}, "EntryID": {"open"}, "Stance": {"contradicts"}}
	code, body := app.do(t, http.MethodPost, "/cases/A/investigation/add", "application/x-www-form-urlencoded", form.Encode(),
		http.Header{"Cookie": {app.cookie(t, "user").String()}, "X-Up-Mode": {"drawer"}})
	assert.Equal(t, http.StatusOK, code)
	assert.Empty(t, body)

	for _, page := range []string{"investigation/", "investigation/new", "investigation/open", "investigation/add?record=assets/as1",
		"assets/", "events/", "indicators/", "malware/", "evidences/", "tasks/", "tasks/new"} {
		code, body := app.do(t, http.MethodGet, "/cases/A/"+page, "", "", http.Header{"Cookie": {app.cookie(t, "user").String()}})
		assert.Equal(t, http.StatusOK, code, page)
		if strings.HasSuffix(page, "s/") {
			assert.Contains(t, body, "Investigation", page)
		}
	}
}

// The number survives edits and a change of kind, and can't be set.
func TestInvestigationHandle(t *testing.T) {
	app := newInvApp(t)
	save := func(id string, body map[string]any) model.InvestigationEntry {
		_, resp := app.json(t, "user", http.MethodPost, "/cases/A/investigation/"+id, body)
		e := model.InvestigationEntry{}
		require.NoError(t, json.Unmarshal([]byte(resp), &e), resp)
		return e
	}
	first := save("new", map[string]any{"Title": "a", "Kind": "x-Question", "Number": 9})
	second := save("new", map[string]any{"Title": "b", "Kind": "x-Lead"})
	assert.Equal(t, []string{"X-001", "X-002"}, []string{first.Handle(), second.Handle()})
	assert.Equal(t, 1, save(first.ID, map[string]any{"Kind": "x-Lead", "Number": 7}).Number)

	require.NoError(t, app.db.DeleteInvestigationEntry("A", first.ID))
	assert.Equal(t, 3, save("new", map[string]any{"Title": "c", "Kind": "x-Lead"}).Number)

	_, err := app.db.CloneCaseContents("A", model.Case{ID: "T", Name: "tpl", IsTemplate: true})
	require.NoError(t, err)
	list, err := app.db.ListInvestigation("T")
	require.NoError(t, err)
	assert.Equal(t, []int{2, 3}, []int{list[0].Number, list[1].Number})
}

func TestInvestigationOrder(t *testing.T) {
	app := newInvApp(t)
	for _, e := range []model.InvestigationEntry{
		{ID: "closed", Title: "a closed high", Priority: "x-High", Outcome: "x-Answered", Answer: "y"},
		{ID: "none", Title: "b no priority"},
		{ID: "low", Title: "c low", Priority: "x-Low"},
		{ID: "high", Title: "d high", Priority: "x-High"},
		{ID: "kidclosed", Title: "e", Priority: "x-High", Outcome: "x-Answered", Answer: "y", ParentID: new("low")},
		{ID: "kidnone", Title: "f", ParentID: new("low")},
		{ID: "kidmid", Title: "g", Priority: "x-Medium", ParentID: new("low")},
	} {
		// parents must exist before their children
		app.entry(t, e)
	}

	list, err := app.db.ListInvestigation("A")
	require.NoError(t, err)
	ids := []string{}
	for _, e := range list {
		ids = append(ids, e.ID)
	}
	assert.Equal(t, []string{"high", "low", "kidmid", "kidnone", "kidclosed", "none", "closed"}, ids)
}

// seedInvestigation adds a nested pair with links and a comment to A.
func seedInvestigation(t *testing.T, app invApp) {
	t.Helper()
	require.NoError(t, app.db.SaveUser(model.User{ID: "u1", Name: "Ana", Login: "ana"}))
	app.entry(t, model.InvestigationEntry{ID: "top", Title: "parent", Priority: "x-High", OwnerID: new("u1"),
		Answer: "phishing", Confidence: "x-Low", Outcome: "x-Answered",
		Custom: model.Custom{"Ticket": "1"}, Supports: []string{"events/ev1"}, Contradicts: []string{"assets/as1"}})
	app.entry(t, model.InvestigationEntry{ID: "child", Title: "follow up", ParentID: new("top"), Context: []string{"indicators/in1"}})
	require.NoError(t, app.db.SaveComment("A", model.Comment{ID: "c1", Kind: "investigation", ObjectID: "top", Message: "hm"}))
}

func TestInvestigationClone(t *testing.T) {
	app := newInvApp(t)
	seedInvestigation(t, app)

	_, err := app.db.CloneCaseContents("A", model.Case{ID: "T", Name: "tpl", IsTemplate: true})
	require.NoError(t, err)
	list, err := app.db.ListInvestigation("T")
	require.NoError(t, err)
	require.Len(t, list, 2)
	top, child := list[0], list[1]
	assert.Equal(t, []any{"parent", "x-Question", "x-High", model.Custom{"Ticket": "1"}},
		[]any{top.Title, top.Kind, top.Priority, top.Custom})
	assert.Equal(t, []any{"", "", "", (*string)(nil)}, []any{top.Answer, top.Confidence, top.Outcome, top.OwnerID})
	assert.Empty(t, append(append(top.Supports, top.Contradicts...), child.Context...))
	assert.Equal(t, top.ID, *child.ParentID)
}

func TestInvestigationArchive(t *testing.T) {
	app := newInvApp(t)
	seedInvestigation(t, app)

	check := func(db *model.Store, cid string) {
		t.Helper()
		list, err := db.ListInvestigation(cid)
		require.NoError(t, err)
		require.Len(t, list, 2)
		top, child := list[0], list[1]
		assert.Equal(t, top.ID, *child.ParentID)
		assert.Nil(t, top.OwnerID)
		assert.Equal(t, "x-Answered", top.Outcome)
		records, err := db.ListLinkedRecords(cid)
		require.NoError(t, err)
		assert.Len(t, records.Select(top.Supports).Events, 1)
		assert.Len(t, records.Select(top.Contradicts).Assets, 1)
		assert.Len(t, records.Select(child.Context).Indicators, 1)
		comments, err := db.ListComments(cid, "investigation", top.ID)
		require.NoError(t, err)
		assert.Len(t, comments, 1)
	}

	_, err := app.db.ForkCase("A", model.Case{ID: "F", Name: "fork"})
	require.NoError(t, err)
	check(app.db, "F")

	zr := openZip(t, exportToBuffer(t, app.db, "A"))
	arch, err := readCaseArchive(zr)
	require.NoError(t, err)
	dst := setupArchiveDB(t)
	require.NoError(t, dst.ImportCaseArchive(arch))
	check(dst, "A")
}

func TestInvestigationCSV(t *testing.T) {
	app := newInvApp(t)
	seedInvestigation(t, app)

	code, export := app.do(t, http.MethodGet, "/cases/A/investigation/export/csv", "", "",
		http.Header{"Cookie": {app.cookie(t, "user").String()}})
	require.Equal(t, http.StatusOK, code)
	require.NoError(t, app.db.DeleteInvestigationEntry("A", "top"))
	require.NoError(t, app.db.DeleteInvestigationEntry("A", "child"))

	h := &Handler{Store: app.db}
	importCSV := func(body string) int {
		rec := httptest.NewRecorder()
		h.InvestigationImport(rec, newGenericCSVImportRequest(t, "/cases/{cid}/investigation/import/csv", "A", body))
		return rec.Code
	}
	require.Equal(t, http.StatusSeeOther, importCSV(export))
	assert.Equal(t, "top", *app.get(t, "child").ParentID)
	assert.Equal(t, "u1", *app.get(t, "top").OwnerID)

	body := strings.Join(investigationCSV.Columns, ",") + "\n" +
		"k,p,x-Lead,kid,,,,,,\n" +
		"p,,x-Lead,later parent,,,,,,\n"
	assert.Equal(t, http.StatusUnprocessableEntity, importCSV(body))
	list, err := app.db.ListInvestigation("A")
	require.NoError(t, err)
	assert.Len(t, list, 2)
}

func TestInvestigationClose(t *testing.T) {
	app := newInvApp(t)
	for _, id := range []string{"a", "b", "c"} {
		app.entry(t, model.InvestigationEntry{ID: id, Title: id})
	}

	form := url.Values{"Name": {"Case A"}, "Severity": {"High"}, "Closed": {"true"}}
	code, body := app.do(t, http.MethodPost, "/cases/A/edit", "application/x-www-form-urlencoded", form.Encode(),
		http.Header{"Cookie": {app.cookie(t, "user").String()}})
	require.Equal(t, http.StatusOK, code, body)
	assert.Contains(t, body, "3 investigation entries still open")
}

func TestInvestigationReport(t *testing.T) {
	t.Chdir(t.TempDir())
	app := newInvApp(t)
	seedInvestigation(t, app)

	buf := &bytes.Buffer{}
	zw := zip.NewWriter(buf)
	f, err := zw.Create("word/document.xml")
	require.NoError(t, err)
	_, err = io.WriteString(f, `<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p><w:r><w:t>`+
		`{{ range .Case.Investigation }}{{ if not .Parent }}[{{ .Title }}|{{ .Answer }}|{{ range .Children }}{{ .Title }} of {{ .Parent.Title }}{{ end }}|`+
		`{{ range .Supports.Events }}{{ .Event }}{{ end }}|{{ range .Contradicts.Assets }}{{ .Name }}{{ end }}]{{ end }}{{ end }}`+
		`</w:t></w:r></w:p></w:body></w:document>`)
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	dir := filepath.Join(model.DataDir, "templates")
	require.NoError(t, os.MkdirAll(dir, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "r.docx"), buf.Bytes(), 0644))

	code, body := app.do(t, http.MethodPost, "/cases/A/render", "application/x-www-form-urlencoded", "Template=r.docx",
		http.Header{"Cookie": {app.cookie(t, "user").String()}})
	require.Equal(t, http.StatusOK, code, body)
	zr, err := zip.NewReader(strings.NewReader(body), int64(len(body)))
	require.NoError(t, err)
	doc, err := zr.Open("word/document.xml")
	require.NoError(t, err)
	out, err := io.ReadAll(doc)
	require.NoError(t, err)
	assert.Contains(t, string(out), "[parent|phishing|follow up of parent|lateral movement|DC01]")
}

func TestInvestigationAccess(t *testing.T) {
	app := newInvApp(t)
	app.entry(t, model.InvestigationEntry{ID: "open", Title: "open"})

	code, _ := app.json(t, "reader", http.MethodGet, "/cases/A/investigation/", nil)
	assert.Equal(t, http.StatusOK, code)
	code, _ = app.json(t, "lonely", http.MethodGet, "/cases/A/investigation/", nil)
	assert.Equal(t, http.StatusForbidden, code)

	body := map[string]any{"Title": "t", "Kind": "x-Lead", "Record": "assets/as1"}
	for _, req := range [][2]string{
		{http.MethodPost, "new"}, {http.MethodPost, "open"}, {http.MethodDelete, "open"}, {http.MethodPost, "add"},
	} {
		code, _ := app.json(t, "reader", req[0], "/cases/A/investigation/"+req[1], body)
		assert.Equal(t, http.StatusForbidden, code, req)
	}
}

func TestInvestigationMCP(t *testing.T) {
	app := newInvApp(t)
	user := app.mcp(t, app.key(t, model.APIKeyTypeMCP, "user"))

	id := user.save("investigation", "A", map[string]any{"Title": "t", "Kind": "x-Lead",
		"Supports": []any{"assets/as1"}, "Context": []any{"events/ev1"}})["ID"].(string)
	user.save("investigation", "A", map[string]any{"ID": id, "Contradicts": []any{"malware/mw1"}, "Context": []any{}})

	got := app.get(t, id)
	assert.Equal(t, []string{"assets/as1"}, got.Supports)
	assert.Equal(t, []string{"malware/mw1"}, got.Contradicts)
	assert.Empty(t, got.Context)
	assert.Contains(t, user.ok("get_value_lists", nil)["ValueLists"].(map[string]any)["InvestigationOutcomes"], "x-Dropped")
}

// TestInvestigationMigration runs the migration up and down on a database with
// an existing case and task.
func TestInvestigationMigration(t *testing.T) {
	db, err := model.Connect("file:" + t.TempDir() + "/test.db?_pragma=foreign_keys(ON)")
	require.NoError(t, err)
	t.Cleanup(func() { db.RawConn.Close() })
	m, err := db.NewMigrate()
	require.NoError(t, err)
	require.NoError(t, m.Migrate(52))
	require.NoError(t, db.SaveCase(model.Case{ID: "A", Name: "Case A"}))
	require.NoError(t, db.DB.Exec("INSERT INTO tasks (id, case_id, type, task, done, date_due) VALUES ('t1', 'A', 'Other', 't', 0, '')").Error)

	require.NoError(t, m.Steps(1))
	insert := "INSERT INTO investigation (id, case_id, kind, title) VALUES ('top', 'A', 'Question', 'top'), ('kid', 'A', 'Lead', 'kid')"
	require.NoError(t, db.DB.Exec(insert).Error)
	require.NoError(t, db.DB.Exec("UPDATE tasks SET entry_id = 'kid'").Error)
	require.NoError(t, m.Steps(-1))
	require.NoError(t, m.Steps(1))
	var n int64
	require.NoError(t, db.DB.Table("tasks").Count(&n).Error)
	assert.EqualValues(t, 1, n)

	require.NoError(t, db.DB.Exec(insert).Error)
	require.NoError(t, m.Migrate(56))
	for id, handle := range map[string]string{"top": "Q-001", "kid": "L-002"} {
		e, err := db.GetInvestigationEntry("A", id)
		require.NoError(t, err)
		assert.Equal(t, handle, e.Handle())
	}
	require.NoError(t, m.Migrate(53))
}
