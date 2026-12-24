package handler

import (
	"bytes"
	"encoding/json"
	"maps"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/sprungknoedl/dagobert/internal/auth"
	"github.com/sprungknoedl/dagobert/internal/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// flashToast returns the decoded value of the flash_toast cookie set on rec
// (unset if the cookie is absent or was cleared via a non-negative MaxAge).
func flashToast(t *testing.T, rec *httptest.ResponseRecorder) (string, bool) {
	t.Helper()
	for _, c := range rec.Result().Cookies() {
		if c.Name != flashToastCookie {
			continue
		}
		if c.MaxAge < 0 {
			return "", false
		}
		msg, err := url.QueryUnescape(c.Value)
		if err != nil {
			t.Fatal(err)
		}
		return msg, true
	}
	return "", false
}

// newJSONRequest builds the POST an API client sends: a JSON body that the
// handler answers with JSON.
func newJSONRequest(t *testing.T, path string, body any) *http.Request {
	t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(b))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json")
	return r
}

// TestCollectCustomJSON checks that a JSON body keeps the Custom map it
// decoded instead of having it replaced by the (empty) form values.
func TestCollectCustomJSON(t *testing.T) {
	r := newJSONRequest(t, "/", nil)
	got := CollectCustom(r, model.Custom{"Ticket": "INC-1"})
	if got["Ticket"] != "INC-1" {
		t.Errorf("got custom %v, want Ticket=INC-1", got)
	}
}

// newCSVImportRequest builds the multipart POST ImportCSV expects: a "file"
// field carrying the CSV body, addressed at the given case.
func newCSVImportRequest(t *testing.T, cid, body string) *http.Request {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("file", "import.csv")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write([]byte(body)); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}

	r := httptest.NewRequest(http.MethodPost, "/cases/"+cid+"/events/import/csv", &buf)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	r.SetPathValue("cid", cid)
	return r
}

func TestImportCSVRollback(t *testing.T) {
	db := setupArchiveDB(t)
	kase := seedCase(t, db)
	before, err := db.ListEvents(kase.ID)
	if err != nil {
		t.Fatal(err)
	}

	body := "ID,Time,Type,Assets,Indicators,Event,Raw,Source,Custom\n" +
		",not-a-time,Other,,,first,,,\n" + // row 2: bad
		",2026-01-01T00:00:00Z,Other,,,second,,,\n" + // row 3: good
		",also-not-a-time,Other,,,third,,,\n" // row 4: bad

	h := &Handler{Store: db}
	r := newCSVImportRequest(t, kase.ID, body)
	rec := httptest.NewRecorder()
	h.EventImportCSV(rec, r)

	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusUnprocessableEntity)
	}
	got := rec.Body.String()
	if !strings.Contains(got, "Row 2:") {
		t.Errorf("response missing Row 2 error: %s", got)
	}
	if !strings.Contains(got, "Row 4:") {
		t.Errorf("response missing Row 4 error: %s", got)
	}

	after, err := db.ListEvents(kase.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(before) {
		t.Errorf("event count changed from %d to %d — a failed import must not commit anything", len(before), len(after))
	}
	if msg, ok := flashToast(t, rec); ok {
		t.Errorf("flash toast = %q, want unset — a failed import must not show a success toast", msg)
	}
}

func TestImportCSVCommit(t *testing.T) {
	db := setupArchiveDB(t)
	kase := seedCase(t, db)
	before, err := db.ListEvents(kase.ID)
	if err != nil {
		t.Fatal(err)
	}

	body := "ID,Time,Type,Assets,Indicators,Event,Raw,Source,Custom\n" +
		",2026-01-01T00:00:00Z,Other,,,first,,,\n" +
		",2026-01-02T00:00:00Z,Other,,,second,,,\n"

	h := &Handler{Store: db}
	r := newCSVImportRequest(t, kase.ID, body)
	rec := httptest.NewRecorder()
	h.EventImportCSV(rec, r)

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusSeeOther)
	}
	wantURI := "/cases/" + kase.ID + "/events/"
	if got := rec.Header().Get("Location"); got != wantURI {
		t.Errorf("redirect location = %q, want %q", got, wantURI)
	}
	wantToast := "Imported 2 records."
	if msg, ok := flashToast(t, rec); !ok || msg != wantToast {
		t.Errorf("flash toast = %q (set=%v), want %q", msg, ok, wantToast)
	}

	after, err := db.ListEvents(kase.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(before)+2 {
		t.Errorf("event count = %d, want %d", len(after), len(before)+2)
	}
}

func TestImportCSVSingular(t *testing.T) {
	db := setupArchiveDB(t)
	kase := seedCase(t, db)

	body := "ID,Time,Type,Assets,Indicators,Event,Raw,Source,Custom\n" +
		",2026-01-01T00:00:00Z,Other,,,first,,,\n"

	h := &Handler{Store: db}
	r := newCSVImportRequest(t, kase.ID, body)
	rec := httptest.NewRecorder()
	h.EventImportCSV(rec, r)

	wantToast := "Imported 1 record."
	if msg, ok := flashToast(t, rec); !ok || msg != wantToast {
		t.Errorf("flash toast = %q (set=%v), want %q", msg, ok, wantToast)
	}
}

func TestRedirectAfterSave(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/cases/case01/assets/new", nil)
	rec := httptest.NewRecorder()

	RedirectAfterSave(rec, r, "/cases/case01/assets/", nil)

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusSeeOther)
	}
	wantToast := "Successfully saved record."
	if msg, ok := flashToast(t, rec); !ok || msg != wantToast {
		t.Errorf("flash toast = %q (set=%v), want %q", msg, ok, wantToast)
	}
}

// TestFlashToastMiddlewareDeliversTheToastOnTheNextRequest is the piece that
// makes the redirect-toast handoff actually work end to end: a save handler
// stages a cookie via SetFlashToast, and it's the *next* request (the
// redirect's target) whose response needs X-Up-Accept-Layer — not the 303
// itself, which Unpoly's XHR follows internally without exposing its headers.
func TestFlashToastMiddleware(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	// first request: a save stages the toast, no downstream header yet
	save := httptest.NewRecorder()
	RedirectAfterSave(save, httptest.NewRequest(http.MethodPost, "/cases/case01/assets/new", nil), "/cases/case01/assets/", nil)
	if got := save.Header().Get("X-Up-Accept-Layer"); got != "" {
		t.Errorf("X-Up-Accept-Layer on the redirect itself = %q, want unset", got)
	}

	// second request: the redirect's target carries the cookie the first
	// response set; FlashToast must turn it into the header here
	follow := httptest.NewRequest(http.MethodGet, "/cases/case01/assets/", nil)
	for _, c := range save.Result().Cookies() {
		follow.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	FlashToast(next).ServeHTTP(rec, follow)

	wantHeader := `{"toast":"Successfully saved record."}`
	if got := rec.Header().Get("X-Up-Accept-Layer"); got != wantHeader {
		t.Errorf("X-Up-Accept-Layer = %q, want %q", got, wantHeader)
	}
	if msg, ok := flashToast(t, rec); ok {
		t.Errorf("flash toast = %q, want the cookie cleared after it fires once", msg)
	}
}

func TestImportCSVStructural(t *testing.T) {
	db := setupArchiveDB(t)
	kase := seedCase(t, db)
	before, err := db.ListEvents(kase.ID)
	if err != nil {
		t.Fatal(err)
	}

	// row 2 has one field too many — wrong column count, not a business-logic
	// error — but the reader must keep going and collect row 3's failure too.
	body := "ID,Time,Type,Assets,Indicators,Event,Raw,Source,Custom\n" +
		",2026-01-01T00:00:00Z,Other,,,first,,,,extra\n" +
		",not-a-time,Other,,,second,,,\n"

	h := &Handler{Store: db}
	r := newCSVImportRequest(t, kase.ID, body)
	rec := httptest.NewRecorder()
	h.EventImportCSV(rec, r)

	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusUnprocessableEntity)
	}
	got := rec.Body.String()
	if !strings.Contains(got, "Row 2:") {
		t.Errorf("response missing structural Row 2 error: %s", got)
	}
	if !strings.Contains(got, "Row 3:") {
		t.Errorf("response missing Row 3 error — reader aborted instead of collecting: %s", got)
	}

	after, err := db.ListEvents(kase.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(before) {
		t.Errorf("event count changed from %d to %d — a failed import must not commit anything", len(before), len(after))
	}
}

func TestCanModifyComment(t *testing.T) {
	comment := model.Comment{Author: "alice"}

	tests := []struct {
		name string
		user model.User
		want bool
	}{
		{"author can modify own comment", model.User{Login: "alice", Role: "User"}, true},
		{"other user cannot modify", model.User{Login: "bob", Role: "User"}, false},
		{"administrator can modify any comment", model.User{Login: "bob", Role: "Administrator"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := canModifyComment(tt.user, comment); got != tt.want {
				t.Errorf("canModifyComment(%+v, %+v) = %v, want %v", tt.user, comment, got, tt.want)
			}
		})
	}
}

// TestPartialUpdate checks that a JSON save of an existing record, or case,
// only changes the fields in the body.
func TestPartialUpdate(t *testing.T) {
	t.Chdir(t.TempDir()) // evidence lives in the relative data directory
	app := newTestApp(t)
	db := app.db
	key := http.Header{auth.HeaderApiKey: {app.key(t, "API", "")}}
	owner := "user"
	custom := func() model.Custom { return model.Custom{"Ticket": "INC-1", "Team": "blue"} }
	due := model.Time(mustTime(t, "2026-03-01T00:00:00Z"))

	require.NoError(t, db.SaveCase(model.Case{ID: "A", Name: "Case A", Severity: "High", Summary: "sum",
		OpenedAt: model.Date(mustTime(t, "2026-01-01T00:00:00Z")), Custom: custom(),
		Assignees: []model.User{{ID: owner, Name: "Uma User", Login: "uma", Role: "User"}}}))
	require.NoError(t, db.SaveAsset("A", model.Asset{ID: "as1", Name: "WKS", Type: "Other", Status: "Accessed", Notes: "n", Custom: custom()}))
	require.NoError(t, db.SaveIndicator("A", model.Indicator{ID: "in1", Value: "v", Type: "IP", Status: "Confirmed", TLP: "TLP:RED", Notes: "n", Flagged: true, Custom: custom()}, true))
	require.NoError(t, db.SaveEvent("A", model.Event{ID: "ev1", Type: "Other", Event: "e", Raw: "raw", Flagged: true, Time: due,
		Techniques: model.Strings{"T1059"}, Assets: []model.Asset{{ID: "as1"}}, Indicators: []model.Indicator{{ID: "in1"}}, Custom: custom()}, true))
	require.NoError(t, db.SaveMalware("A", model.Malware{ID: "ma1", Path: "p", Hash: "abc", Status: "Suspicious", Notes: "n", Asset: model.Asset{ID: "as1"}, Custom: custom()}))
	require.NoError(t, db.SaveTask("A", model.Task{ID: "ta1", Task: "t", Type: "Other", Done: true, DateDue: due, OwnerID: &owner, Custom: custom()}))
	require.NoError(t, db.SaveNote("A", model.Note{ID: "no1", Title: "t", Category: "c", Description: "d", Custom: custom()}))
	require.NoError(t, db.SaveEvidence("A", model.Evidence{ID: "vi1", Name: "disk.raw", Type: "Other", Fileless: true, Notes: "n", StartsAt: due, Custom: custom()}))
	require.NoError(t, db.SaveComment("A", model.Comment{ID: "co1", Kind: "tasks", ObjectID: "ta1", Author: "uma", Message: "m", Time: due}))

	for _, tc := range []struct {
		path     string
		field    string         // the single field updated
		cleared  map[string]any // optional values cleared with "" and []
		required string
	}{
		{"/cases/A/edit", "Summary", map[string]any{"Classification": "", "OpenedAt": "", "Assignees": []string{}}, "Name"},
		{"/cases/A/assets/as1", "Addr", map[string]any{"Notes": ""}, "Name"},
		{"/cases/A/indicators/in1", "Source", map[string]any{"Notes": ""}, "Value"},
		{"/cases/A/events/ev1", "Source", map[string]any{"Raw": "", "Techniques": []string{}, "Assets": []string{}, "Indicators": []string{}}, "Event"},
		{"/cases/A/malware/ma1", "Notes", map[string]any{"Asset": map[string]any{"ID": ""}}, "Path"},
		{"/cases/A/tasks/ta1", "Task", map[string]any{"DateDue": "", "OwnerID": ""}, "Task"},
		{"/cases/A/notes/no1", "Title", map[string]any{"Description": ""}, "Title"},
		{"/cases/A/evidences/vi1", "Source", map[string]any{"Notes": "", "StartsAt": ""}, "Name"},
		{"/cases/A/comments/tasks/ta1/co1", "Message", nil, "Message"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			post := func(body map[string]any) (int, map[string]any) {
				b, err := json.Marshal(body)
				require.NoError(t, err)
				code, out := app.do(t, http.MethodPost, tc.path, "application/json", string(b), key)
				record := map[string]any{}
				require.NoError(t, json.Unmarshal([]byte(out), &record), out)
				return code, record
			}

			// an empty body returns the record as stored
			code, before := post(map[string]any{})
			require.Equal(t, http.StatusCreated, code, before)

			code, after := post(map[string]any{tc.field: "updated"})
			require.Equal(t, http.StatusCreated, code, after)
			before[tc.field] = "updated"
			assert.Equal(t, before, after)
			_, stored := post(map[string]any{})
			assert.Equal(t, after, stored)

			code, _ = post(map[string]any{tc.required: ""})
			assert.Equal(t, http.StatusUnprocessableEntity, code)

			if tc.cleared == nil {
				return
			}
			body := maps.Clone(tc.cleared)
			body["Custom"] = map[string]string{"Ticket": ""}
			code, _ = post(body)
			require.Equal(t, http.StatusCreated, code)
			_, stored = post(map[string]any{})
			assert.Equal(t, map[string]any{"Team": "blue"}, stored["Custom"])
			for field := range tc.cleared {
				switch v := stored[field].(type) {
				case nil:
				case []any:
					assert.Empty(t, v, field)
				case map[string]any:
					assert.Empty(t, v["ID"], field)
				case string:
					assert.True(t, v == "" || strings.HasPrefix(v, "0001-01-01"), "%s = %q", field, v)
				default:
					t.Errorf("%s = %v", field, v)
				}
			}
		})
	}

	// unknown IDs
	before := app.snapshot(t, "A")
	for _, path := range []string{"/cases/nope/edit", "/cases/A/assets/nope", "/cases/A/indicators/nope",
		"/cases/A/events/nope", "/cases/A/malware/nope", "/cases/A/tasks/nope", "/cases/A/notes/nope",
		"/cases/A/evidences/nope", "/cases/A/comments/tasks/ta1/nope"} {
		code, _ := app.do(t, http.MethodPost, path, "application/json",
			`{"Name":"x","Title":"x","Category":"x","Message":"x"}`, key)
		assert.Equal(t, http.StatusNotFound, code, path)
	}
	assert.Equal(t, before, app.snapshot(t, "A"))
	cases, err := db.ListCases()
	require.NoError(t, err)
	assert.Len(t, cases, 2)

	// a form save still replaces the record, so unchecking a box works
	code, _ := app.do(t, http.MethodPost, "/cases/A/tasks/ta1", "application/x-www-form-urlencoded", "Task=t&Type=Other", key)
	require.Less(t, code, 400)
	task, err := db.GetTask("A", "ta1")
	require.NoError(t, err)
	assert.False(t, task.Done)
}
