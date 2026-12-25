package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alexedwards/scs/v2"
	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/database/sqlite"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	mcpclient "github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/sprungknoedl/dagobert/internal/auth"
	"github.com/sprungknoedl/dagobert/internal/model"
	"github.com/sprungknoedl/dagobert/internal/modules"
	"github.com/sprungknoedl/dagobert/internal/modules/webhook"
	"github.com/sprungknoedl/dagobert/pkg/attck"
	"github.com/sprungknoedl/dagobert/pkg/timesketch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testApp is the real route table behind the key, session and permission
// checks, with cases A and B and one user per role.
type testApp struct {
	db      *model.Store
	acl     *auth.ACL
	session *scs.SessionManager
	srv     *httptest.Server
}

func newTestApp(t *testing.T) *testApp {
	t.Helper()
	// a file rather than :memory:, which every pooled connection would get its
	// own empty copy of
	db, err := model.Connect("file:" + t.TempDir() + "/test.db?_pragma=foreign_keys(ON)")
	require.NoError(t, err)
	t.Cleanup(func() { db.RawConn.Close() })
	source, err := iofs.New(model.Migrations, "migrations")
	require.NoError(t, err)
	driver, err := sqlite.WithInstance(db.RawConn, &sqlite.Config{})
	require.NoError(t, err)
	m, err := migrate.NewWithInstance("iofs", source, "sqlite", driver)
	require.NoError(t, err)
	require.NoError(t, m.Up())

	require.NoError(t, db.SaveCase(model.Case{ID: "A", Name: "Case A", Severity: "High"}))
	require.NoError(t, db.SaveCase(model.Case{ID: "B", Name: "Case B", Severity: "High"}))

	acl := auth.NewACL(db)
	for _, user := range []model.User{
		{ID: "admin", Name: "Ada Admin", Login: "ada", Role: "Administrator"},
		{ID: "user", Name: "Uma User", Login: "uma", Role: "User"},
		{ID: "reader", Name: "Rita Reader", Login: "rita", Role: "Read-Only"},
		{ID: "lonely", Name: "Lou Lonely", Login: "lou", Role: "User"},
	} {
		require.NoError(t, db.SaveUser(user))
		require.NoError(t, acl.SaveUserRole(user.ID, user.Role))
	}
	require.NoError(t, acl.SaveUserPermissions("user", "User", []string{"A"}))
	require.NoError(t, acl.SaveUserPermissions("reader", "Read-Only", []string{"A"}))

	session := scs.New()
	a, err := auth.New(db, acl, session)
	require.NoError(t, err)
	h := &Handler{Store: db, ACL: acl, Mitre: &attck.KB{}, Timesketch: timesketch.NewClient(timesketch.Config{})}

	chain := a.Require(acl.Protect(securedRoutes(h, a)))
	chain = a.LoadUser(chain)
	chain = session.LoadAndSave(chain)
	chain = auth.ApiKeyMiddleware(db)(chain)
	srv := httptest.NewServer(chain)
	t.Cleanup(srv.Close)

	return &testApp{db: db, acl: acl, session: session, srv: srv}
}

// key stores a new key of the given type and returns its plaintext.
func (app *testApp) key(t *testing.T, typ, uid string) string {
	t.Helper()
	plaintext, hash, hint := model.GenerateAPIKey()
	obj := model.APIKey{Key: hash, Hint: hint, Name: typ + " " + uid, Type: typ}
	if uid != "" {
		obj.UserID = &uid
	}
	require.NoError(t, app.db.SaveAPIKey(obj))
	return plaintext
}

// cookie signs uid in and returns the session cookie.
func (app *testApp) cookie(t *testing.T, uid string) *http.Cookie {
	t.Helper()
	ctx, err := app.session.Load(context.Background(), "")
	require.NoError(t, err)
	app.session.Put(ctx, auth.SessionUserID, uid)
	token, _, err := app.session.Commit(ctx)
	require.NoError(t, err)
	return &http.Cookie{Name: app.session.Cookie.Name, Value: token}
}

// do sends a request without following redirects and returns status and body.
func (app *testApp) do(t *testing.T, method, path, contentType, body string, header http.Header) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, app.srv.URL+path, strings.NewReader(body))
	require.NoError(t, err)
	maps.Copy(req.Header, header)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	require.NoError(t, err)
	defer res.Body.Close()
	out, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	return res.StatusCode, string(out)
}

type mcpSession struct {
	t      *testing.T
	client *mcpclient.Client
}

func (app *testApp) mcp(t *testing.T, key string) mcpSession {
	t.Helper()
	c, err := mcpclient.NewStreamableHttpClient(app.srv.URL+"/mcp",
		transport.WithHTTPHeaders(map[string]string{auth.HeaderApiKey: key}))
	require.NoError(t, err)
	t.Cleanup(func() { c.Close() })
	require.NoError(t, c.Start(context.Background()))
	_, err = c.Initialize(context.Background(), mcp.InitializeRequest{})
	require.NoError(t, err)
	return mcpSession{t, c}
}

// call runs a tool and returns its text, and false if the call failed.
func (s mcpSession) call(name string, args map[string]any) (string, bool) {
	s.t.Helper()
	req := mcp.CallToolRequest{}
	req.Params.Name = name
	req.Params.Arguments = args
	res, err := s.client.CallTool(context.Background(), req)
	if err != nil {
		return err.Error(), false
	}
	require.Len(s.t, res.Content, 1)
	return res.Content[0].(mcp.TextContent).Text, !res.IsError
}

// ok runs a tool that must succeed and decodes its result.
func (s mcpSession) ok(name string, args map[string]any) map[string]any {
	s.t.Helper()
	text, ok := s.call(name, args)
	require.True(s.t, ok, "%s: %s", name, text)
	out := map[string]any{}
	require.NoError(s.t, json.Unmarshal([]byte(text), &out))
	return out
}

// save saves one record, which must succeed, and returns it.
func (s mcpSession) save(typ, cid string, record map[string]any) map[string]any {
	s.t.Helper()
	out := s.ok("save_"+typ, map[string]any{"case_id": cid, "records": []any{record}})
	result := out["results"].([]any)[0].(map[string]any)
	require.NotContains(s.t, result, "error", "%s: %v", typ, result)
	return result["record"].(map[string]any)
}

func (s mcpSession) tools() []string {
	s.t.Helper()
	res, err := s.client.ListTools(context.Background(), mcp.ListToolsRequest{})
	require.NoError(s.t, err)
	names := []string{}
	for _, tool := range res.Tools {
		require.NotNil(s.t, tool.Annotations.ReadOnlyHint, tool.Name)
		write := strings.HasPrefix(tool.Name, "save_") || tool.Name == "create_case" || tool.Name == "update_case"
		assert.Equal(s.t, !write, *tool.Annotations.ReadOnlyHint, tool.Name)
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	return names
}

var (
	recordTypes = []string{"events", "assets", "indicators", "malware", "tasks", "investigation", "notes", "evidences", "comments"}
	sampleData  = map[string]map[string]any{
		"events":        {"Time": "2026-01-02T03:04:05Z", "Type": "Other", "Event": "login"},
		"assets":        {"Status": "Under investigation", "Type": "Other", "Name": "WKS-01"},
		"indicators":    {"Status": "Under investigation", "Type": "IP", "Value": "192.0.2.1", "TLP": "TLP:GREEN"},
		"malware":       {"Status": "Suspicious", "Path": "evil.exe", "Hash": "abc123"},
		"tasks":         {"Type": "Other", "Task": "isolate"},
		"investigation": {"Kind": "Question", "Title": "how did they get in?"},
		"notes":         {"Title": "summary", "Category": "General"},
		"evidences":     {"Type": "Other", "Name": "disk.raw"},
	}
)

// saveAll saves one record of every type and returns their IDs.
func saveAll(s mcpSession, cid string) map[string]string {
	s.t.Helper()
	ids := map[string]string{}
	for _, typ := range recordTypes {
		record := sampleData[typ]
		if typ == "comments" {
			record = map[string]any{"Kind": "tasks", "ObjectID": ids["tasks"], "Message": "done soon"}
		}
		ids[typ] = s.save(typ, cid, record)["ID"].(string)
	}
	return ids
}

func listArgs(typ, cid string, ids map[string]string) map[string]any {
	args := map[string]any{"case_id": cid}
	if typ == "comments" {
		args["kind"], args["object_id"] = "tasks", ids["tasks"]
	}
	return args
}

func (app *testApp) snapshot(t *testing.T, cid string) string {
	t.Helper()
	kase, err := app.db.GetCaseFull(cid)
	require.NoError(t, err)
	out, err := json.Marshal(kase)
	require.NoError(t, err)
	return string(out)
}

func TestMCPCaseAccess(t *testing.T) {
	t.Chdir(t.TempDir()) // evidence lives in the relative data directory
	app := newTestApp(t)
	user := app.mcp(t, app.key(t, model.APIKeyTypeMCP, "user"))
	reader := app.mcp(t, app.key(t, model.APIKeyTypeMCP, "reader"))
	admin := app.mcp(t, app.key(t, model.APIKeyTypeMCP, "admin"))

	ids := saveAll(user, "A")
	for _, typ := range recordTypes {
		for _, s := range []mcpSession{user, reader, admin} {
			assert.EqualValues(t, 1, s.ok("list_"+typ, listArgs(typ, "A", ids))["total"], typ)
		}
	}

	comments, err := app.db.ListComments("A", "tasks", ids["tasks"])
	require.NoError(t, err)
	assert.Equal(t, "uma", comments[0].Author)
	logs, err := app.db.ListEvidenceLogs("A")
	require.NoError(t, err)
	require.Len(t, logs, 1)
	assert.Contains(t, logs[0].User, "uma")

	// the other case
	bIDs := saveAll(admin, "B")
	before := app.snapshot(t, "B")
	for _, typ := range recordTypes {
		_, ok := user.call("list_"+typ, listArgs(typ, "B", bIDs))
		assert.False(t, ok, "list_"+typ)

		record := sampleData[typ]
		if typ == "comments" {
			record = map[string]any{"Kind": "tasks", "ObjectID": bIDs["tasks"], "Message": "x"}
		}
		_, ok = user.call("save_"+typ, map[string]any{"case_id": "B", "records": []any{record}})
		assert.False(t, ok, "save_"+typ)
	}
	_, ok := user.call("get_case", map[string]any{"case_id": "B"})
	assert.False(t, ok)
	_, ok = user.call("update_case", map[string]any{"case_id": "B", "Summary": "x"})
	assert.False(t, ok)
	assert.Equal(t, before, app.snapshot(t, "B"))

	// an ID of another case is unknown in this one
	out := user.ok("save_assets", map[string]any{"case_id": "A", "records": []any{
		map[string]any{"ID": bIDs["assets"], "Name": "hijack"},
		map[string]any{"ID": "../../B/assets/" + bIDs["assets"], "Name": "hijack"},
	}})
	for _, result := range out["results"].([]any) {
		assert.Contains(t, result, "error")
	}
	for _, cid := range []string{"A/../B", "B/", ".."} {
		_, ok = user.call("list_assets", map[string]any{"case_id": cid})
		assert.False(t, ok, cid)
	}
	assert.Equal(t, before, app.snapshot(t, "B"))

	list := user.ok("list_cases", nil)
	require.EqualValues(t, 1, list["total"])
	assert.Equal(t, "A", list["records"].([]any)[0].(map[string]any)["ID"])
	assert.EqualValues(t, 2, admin.ok("list_cases", nil)["total"])

	// a Read-Only key reads everything and writes nothing
	before = app.snapshot(t, "A")
	reader.ok("get_case", map[string]any{"case_id": "A"})
	reader.ok("list_cases", nil)
	reader.ok("get_value_lists", nil)
	for _, typ := range recordTypes {
		_, ok = reader.call("save_"+typ, map[string]any{"case_id": "A", "records": []any{sampleData["notes"]}})
		assert.False(t, ok, typ)
	}
	for _, name := range []string{"update_case", "create_case"} {
		_, ok = reader.call(name, map[string]any{"case_id": "A", "Name": "x"})
		assert.False(t, ok, name)
	}
	assert.Equal(t, before, app.snapshot(t, "A"))

	// revoked access applies to the next call
	require.NoError(t, app.acl.SaveCasePermissions("A", nil))
	_, ok = user.call("list_assets", map[string]any{"case_id": "A"})
	assert.False(t, ok)
	_, ok = user.call("save_assets", map[string]any{"case_id": "A", "records": []any{sampleData["assets"]}})
	assert.False(t, ok)
}

func TestMCPToolList(t *testing.T) {
	app := newTestApp(t)

	all := []string{"create_case", "get_case", "get_value_lists", "list_cases", "update_case"}
	for _, typ := range recordTypes {
		all = append(all, "list_"+typ, "save_"+typ)
	}
	slices.Sort(all)
	without := func(drop func(string) bool) []string {
		return slices.DeleteFunc(slices.Clone(all), drop)
	}
	isWrite := func(n string) bool {
		return strings.HasPrefix(n, "save_") || n == "create_case" || n == "update_case"
	}

	user := app.mcp(t, app.key(t, model.APIKeyTypeMCP, "user"))
	assert.Equal(t, without(isWrite), app.mcp(t, app.key(t, model.APIKeyTypeMCP, "reader")).tools())
	assert.Equal(t, without(func(n string) bool { return n == "create_case" }), user.tools())
	assert.Equal(t, all, app.mcp(t, app.key(t, model.APIKeyTypeMCP, "admin")).tools())
	assert.Equal(t, []string{"get_value_lists", "list_cases"},
		app.mcp(t, app.key(t, model.APIKeyTypeMCP, "lonely")).tools())

	_, ok := user.call("create_case", map[string]any{"Name": "x"})
	assert.False(t, ok)

	// a role change applies to the next list
	require.NoError(t, app.db.SaveUser(model.User{ID: "user", Name: "Uma User", Login: "uma", Role: "Read-Only"}))
	require.NoError(t, app.acl.SaveUserRole("user", "Read-Only"))
	require.NoError(t, app.acl.SaveUserPermissions("user", "Read-Only", []string{"A"}))
	assert.Equal(t, without(isWrite), user.tools())
}

func TestMCPCreateAndUpdateCase(t *testing.T) {
	t.Chdir(t.TempDir())
	app := newTestApp(t)
	admin := app.mcp(t, app.key(t, model.APIKeyTypeMCP, "admin"))

	for _, field := range []string{"Closed", "closed", "ClosedAt", "IsTemplate", "ID"} {
		_, ok := admin.call("create_case", map[string]any{"Name": "x", "Severity": "High", field: true})
		assert.False(t, ok, field)
	}
	cases, err := app.db.ListCases()
	require.NoError(t, err)
	assert.Len(t, cases, 2)

	kase := admin.ok("create_case", map[string]any{"Name": "Alert 4711", "Severity": "High", "Assignees": []any{"user"}})
	cid := kase["ID"].(string)
	saveAll(admin, cid)

	admin.ok("update_case", map[string]any{"case_id": cid, "Summary": "contained"})
	got, err := app.db.GetCaseWithAssignees(cid)
	require.NoError(t, err)
	assert.Equal(t, "contained", got.Summary)
	assert.Equal(t, "Alert 4711", got.Name)
	assert.Equal(t, "High", got.Severity)
	assert.False(t, got.OpenedAt.IsZero())
	assert.False(t, got.Closed)
	assert.Len(t, got.Assignees, 1)

	lists := admin.ok("get_value_lists", nil)["ValueLists"].(map[string]any)
	outcome := lists["CaseOutcomes"].([]any)[1].(string)
	admin.ok("update_case", map[string]any{"case_id": cid, "Outcome": outcome})
	_, ok := admin.call("update_case", map[string]any{"case_id": cid, "Summary": "no", "Closed": true})
	assert.False(t, ok)
	got, err = app.db.GetCaseWithAssignees(cid)
	require.NoError(t, err)
	assert.Equal(t, outcome, got.Outcome)
	assert.Equal(t, "contained", got.Summary)

	full := admin.ok("get_case", map[string]any{"case_id": cid})
	assert.Equal(t, map[string]any{"events": 1.0, "assets": 1.0, "indicators": 1.0, "malware": 1.0,
		"tasks": 1.0, "notes": 1.0, "evidences": 1.0, "investigation": 1.0}, full["Counts"])
	for _, key := range []string{"Events", "Assets", "Evidences", "Indicators", "Malware", "Notes", "Tasks"} {
		assert.NotContains(t, full, key)
	}

	require.NoError(t, app.db.SaveEnum(model.ValueListItem{ID: "new1", Category: "EventTypes", Name: "Brand New"}))
	require.NoError(t, app.db.SaveCustomAttribute(model.CustomAttribute{ID: "c1", Entity: "Event", Label: "Ticket", Type: "string"}))
	values := admin.ok("get_value_lists", nil)
	assert.Contains(t, values["ValueLists"].(map[string]any)["EventTypes"], "Brand New")
	assert.Equal(t, "Ticket", values["CustomAttributes"].([]any)[0].(map[string]any)["Label"])
}

func TestMCPBatch(t *testing.T) {
	app := newTestApp(t)
	user := app.mcp(t, app.key(t, model.APIKeyTypeMCP, "user"))

	note := func(title string) any { return map[string]any{"Title": title, "Category": "General"} }
	out := user.ok("save_notes", map[string]any{"case_id": "A",
		"records": []any{note("one"), map[string]any{"Title": "two"}, note("three")}})
	results := out["results"].([]any)
	require.Len(t, results, 3)
	assert.Contains(t, results[0], "record")
	assert.Contains(t, results[1].(map[string]any)["fields"], "Category")
	assert.Contains(t, results[2], "record")

	for _, n := range []int{0, 101} {
		records := []any{}
		for range n {
			records = append(records, note("many"))
		}
		_, ok := user.call("save_notes", map[string]any{"case_id": "A", "records": records})
		assert.False(t, ok, "%d records", n)
	}
	notes, err := app.db.ListNotes("A")
	require.NoError(t, err)
	assert.Len(t, notes, 2)
}

func TestMCPInvalidRecords(t *testing.T) {
	t.Chdir(t.TempDir())
	app := newTestApp(t)
	user := app.mcp(t, app.key(t, model.APIKeyTypeMCP, "user"))

	asset := map[string]any{"Status": "Compromised", "Type": "Server", "Name": "srv"}
	saved := user.save("assets", "A", asset)
	user.save("assets", "A", map[string]any{"ID": saved["ID"], "Name": "srv", "Notes": "n"})
	user.save("assets", "A", map[string]any{"Status": "Compromised", "Type": "Server", "Name": "other"})

	for _, tt := range []struct {
		typ, field string
		record     map[string]any
	}{
		{"assets", "Name", asset},
		{"assets", "Name", map[string]any{"ID": saved["ID"], "Name": "other"}},
		{"evidences", "Type", map[string]any{"Name": "a.log", "Type": "Nope"}},
	} {
		out := user.ok("save_"+tt.typ, map[string]any{"case_id": "A", "records": []any{tt.record}})
		assert.Contains(t, out["results"].([]any)[0].(map[string]any)["fields"], tt.field)
	}
}

func TestMCPAutomationRule(t *testing.T) {
	app := newTestApp(t)
	modules.Modules["Webhook"] = webhook.NewModule()
	require.NoError(t, app.db.SaveHook(model.AutomationRule{ID: "r1", Name: "hook",
		Trigger: "OnIndicatorAdded", Module: "Webhook", Condition: "true", URL: "http://example.com", Enabled: true}))
	require.NoError(t, modules.LoadAutomationRules(app.db))
	t.Cleanup(func() {
		delete(modules.Modules, "Webhook")
		require.NoError(t, app.db.SaveHook(model.AutomationRule{ID: "r1", Module: "Webhook"}))
		require.NoError(t, modules.LoadAutomationRules(app.db))
	})

	user := app.mcp(t, app.key(t, model.APIKeyTypeMCP, "user"))
	id := user.save("indicators", "A", sampleData["indicators"])["ID"].(string)
	jobs, err := app.db.GetJobs(id)
	require.NoError(t, err)
	assert.Len(t, jobs, 1)
}

func TestMCPPaging(t *testing.T) {
	app := newTestApp(t)
	for i := range 60 {
		require.NoError(t, app.db.SaveEvent("A", model.Event{
			ID: fmt.Sprintf("ev%02d", i), Type: "Other", Event: "noise",
			Time: model.Time(mustTime(t, fmt.Sprintf("2026-01-01T00:%02d:00Z", i))),
		}, true))
	}
	require.NoError(t, app.db.SaveEvent("A", model.Event{ID: "ev07", Type: "C2", Event: "Beacon", Flagged: true,
		Time: model.Time(mustTime(t, "2026-01-01T00:07:00Z"))}, true))
	require.NoError(t, app.db.SaveAsset("A", model.Asset{ID: "a1", Name: "one", Type: "Other", Status: "Compromised"}))
	require.NoError(t, app.db.SaveAsset("A", model.Asset{ID: "a2", Name: "two", Type: "Other", Status: "Accessed"}))
	require.NoError(t, app.db.SaveTask("A", model.Task{ID: "t1", Task: "a", Done: true}))
	require.NoError(t, app.db.SaveTask("A", model.Task{ID: "t2", Task: "b"}))

	user := app.mcp(t, app.key(t, model.APIKeyTypeMCP, "user"))
	check := func(tool string, args map[string]any, records int, total float64) {
		t.Helper()
		args["case_id"] = "A"
		out := user.ok(tool, args)
		assert.Len(t, out["records"], records, "%s %v", tool, args)
		assert.EqualValues(t, total, out["total"], "%s %v", tool, args)
	}
	check("list_events", map[string]any{}, 50, 60)
	check("list_events", map[string]any{"offset": 50}, 10, 60)
	check("list_events", map[string]any{"offset": 100}, 0, 60)
	check("list_events", map[string]any{"limit": 1000}, 60, 60)
	check("list_events", map[string]any{"search": "beacon"}, 1, 1)
	check("list_events", map[string]any{"type": "C2"}, 1, 1)
	check("list_events", map[string]any{"flagged": true}, 1, 1)
	check("list_events", map[string]any{"flagged": false, "limit": 1}, 1, 59)
	check("list_events", map[string]any{"from": "2026-01-01T00:10:00Z", "to": "2026-01-01T00:12:00Z"}, 3, 3)
	check("list_events", map[string]any{"from": "2026-01-01T00:58:00Z"}, 2, 2)
	check("list_events", map[string]any{"type": "Other", "to": "2026-01-01T00:07:00Z"}, 7, 7)
	check("list_assets", map[string]any{"status": "Accessed"}, 1, 1)
	check("list_tasks", map[string]any{"done": true}, 1, 1)

	for _, args := range []map[string]any{
		{"limit": 0}, {"offset": -1}, {"limit": 1.5}, {"from": "yesterday"}, {"done": true},
	} {
		args["case_id"] = "A"
		_, ok := user.call("list_events", args)
		assert.False(t, ok, "%v", args)
	}
}

func mustTime(t *testing.T, s string) time.Time {
	t.Helper()
	out, err := time.Parse(time.RFC3339, s)
	require.NoError(t, err)
	return out
}

func TestMCPKeyScope(t *testing.T) {
	app := newTestApp(t)
	mcpKey := app.key(t, model.APIKeyTypeMCP, "user")
	apiKey := app.key(t, "API", "")
	keyed := func(key string) http.Header { return http.Header{auth.HeaderApiKey: {key}} }

	for _, path := range []string{"/cases/A/events/", "/settings/", "/auth/apikeys/"} {
		code, _ := app.do(t, http.MethodGet, path, "", "", keyed(mcpKey))
		assert.Equal(t, http.StatusForbidden, code, path)
	}

	ping := `{"jsonrpc":"2.0","id":1,"method":"ping"}`
	code, _ := app.do(t, http.MethodPost, "/mcp", "application/json", ping, keyed(apiKey))
	assert.Equal(t, http.StatusForbidden, code)
	cookie := app.cookie(t, "admin")
	code, _ = app.do(t, http.MethodPost, "/mcp", "application/json", ping, http.Header{"Cookie": {cookie.String()}})
	assert.Equal(t, http.StatusForbidden, code)

	code, _ = app.do(t, http.MethodPost, "/mcp", "application/json", ping, nil)
	assert.Equal(t, http.StatusUnauthorized, code)

	require.NoError(t, app.db.DeleteUser("user"))
	keys, err := app.db.ListUserAPIKeys("user")
	require.NoError(t, err)
	assert.Empty(t, keys)
	code, _ = app.do(t, http.MethodPost, "/mcp", "application/json", ping, keyed(mcpKey))
	assert.Equal(t, http.StatusUnauthorized, code)
}

func TestMCPKeySelfService(t *testing.T) {
	app := newTestApp(t)
	form := "application/x-www-form-urlencoded"
	as := func(uid string) http.Header { return http.Header{"Cookie": {app.cookie(t, uid).String()}} }

	for _, uid := range []string{"user", "reader"} {
		body := url.Values{"Name": {"agent"}, "Type": {"API"}, "UserID": {"admin"}}.Encode()
		code, _ := app.do(t, http.MethodPost, "/auth/apikeys/new", form, body, as(uid))
		assert.Equal(t, http.StatusOK, code)
		keys, err := app.db.ListUserAPIKeys(uid)
		require.NoError(t, err)
		require.Len(t, keys, 1)
		assert.Equal(t, model.APIKeyTypeMCP, keys[0].Type)
	}
	all, err := app.db.ListAPIKeys()
	require.NoError(t, err)
	assert.Len(t, all, 2)

	other, err := app.db.ListUserAPIKeys("reader")
	require.NoError(t, err)
	path := "/auth/apikeys/" + other[0].Key

	_, page := app.do(t, http.MethodGet, "/auth/apikeys/", "", "", as("user"))
	assert.NotContains(t, page, other[0].Hint)
	code, _ := app.do(t, http.MethodGet, "/auth/apikeys/?edit="+other[0].Key, "", "", as("user"))
	assert.Equal(t, http.StatusNotFound, code)
	code, _ = app.do(t, http.MethodPost, path, form, "Name=stolen", as("user"))
	assert.Equal(t, http.StatusNotFound, code)
	code, _ = app.do(t, http.MethodDelete, path+"?confirm=yes", "", "", as("user"))
	assert.Equal(t, http.StatusNotFound, code)

	code, _ = app.do(t, http.MethodPost, path, form, "Name=renamed", as("reader"))
	assert.Equal(t, http.StatusSeeOther, code)
	other, err = app.db.ListUserAPIKeys("reader")
	require.NoError(t, err)
	assert.Equal(t, "renamed", other[0].Name)
	code, _ = app.do(t, http.MethodDelete, path+"?confirm=yes", "", "", as("reader"))
	assert.Equal(t, http.StatusSeeOther, code)
	other, err = app.db.ListUserAPIKeys("reader")
	require.NoError(t, err)
	assert.Empty(t, other)

	// built-in principals have no keys of their own
	code, _ = app.do(t, http.MethodPost, "/auth/apikeys/new", form, "Name=x",
		http.Header{auth.HeaderApiKey: {app.key(t, "API", "")}})
	assert.Equal(t, http.StatusForbidden, code)
}

func TestMCPKeySettings(t *testing.T) {
	app := newTestApp(t)
	form := "application/x-www-form-urlencoded"
	admin := http.Header{"Cookie": {app.cookie(t, "admin").String()}}
	post := func(key string, values url.Values) int {
		code, _ := app.do(t, http.MethodPost, "/settings/api-keys/"+key, form, values.Encode(), admin)
		return code
	}

	for _, uid := range []string{"", "<system>", "<donald>", "nobody"} {
		code := post("new", url.Values{"Name": {"agent"}, "Type": {"MCP"}, "UserID": {uid}})
		assert.Equal(t, http.StatusUnprocessableEntity, code, uid)
	}
	assert.Equal(t, http.StatusOK, post("new", url.Values{"Name": {"agent"}, "Type": {"MCP"}, "UserID": {"user"}}))
	keys, err := app.db.ListUserAPIKeys("user")
	require.NoError(t, err)
	require.Len(t, keys, 1)

	// neither type nor user of an existing key change
	assert.Equal(t, http.StatusUnprocessableEntity, post(keys[0].Key, url.Values{"Name": {"agent"}, "Type": {"API"}}))
	assert.Equal(t, http.StatusSeeOther, post(keys[0].Key, url.Values{"Name": {"new name"}, "Type": {"MCP"}, "UserID": {"admin"}}))
	got, err := app.db.GetAPIKey(keys[0].Key)
	require.NoError(t, err)
	assert.Equal(t, "new name", got.Name)
	require.NotNil(t, got.UserID)
	assert.Equal(t, "user", *got.UserID)

	_, page := app.do(t, http.MethodGet, "/settings/api-keys/", "", "", admin)
	assert.Contains(t, page, "Uma User")
}

func TestUserSave(t *testing.T) {
	app := newTestApp(t)
	admin := http.Header{"Cookie": {app.cookie(t, "admin").String()}}
	post := func(path, id, login string) int {
		values := url.Values{"ID": {id}, "Role": {"User"}, "Name": {login}, "Login": {login}}
		code, _ := app.do(t, http.MethodPost, "/settings/users/"+path, "application/x-www-form-urlencoded", values.Encode(), admin)
		return code
	}

	assert.Equal(t, http.StatusSeeOther, post("new", "new", "generated"))
	got, err := app.db.GetUserByLogin("generated")
	require.NoError(t, err)
	assert.Len(t, got.ID, 32)

	assert.Equal(t, http.StatusSeeOther, post("new", "my-oid", "chosen"))
	got, err = app.db.GetUser("my-oid")
	require.NoError(t, err)
	assert.Equal(t, "chosen", got.Login)

	// creating never overwrites an existing user
	assert.Equal(t, http.StatusUnprocessableEntity, post("new", "admin", "hijack"))
	assert.Equal(t, http.StatusSeeOther, post("user", "user", "renamed"))
	got, err = app.db.GetUser("user")
	require.NoError(t, err)
	assert.Equal(t, "renamed", got.Login)
}

func TestCaseManager(t *testing.T) {
	app := newTestApp(t)
	manager := model.User{ID: "manager", Name: "Mia Manager", Login: "mia", Role: "Case Manager"}
	require.NoError(t, app.db.SaveUser(manager))
	require.NoError(t, app.acl.SaveUserRole(manager.ID, manager.Role))
	require.NoError(t, app.db.SaveCase(model.Case{ID: "T", Name: "Template", Severity: "High", IsTemplate: true}))
	require.NoError(t, app.db.SaveNote("T", model.Note{ID: "n1", CaseID: "T", Title: "Checklist"}))

	do := func(uid, method, path string, values url.Values) int {
		code, _ := app.do(t, method, path, "application/x-www-form-urlencoded", values.Encode(),
			http.Header{"Cookie": {app.cookie(t, uid).String()}})
		return code
	}
	create := func(template string) int {
		return do("manager", http.MethodPost, "/cases/new", url.Values{"Name": {"Mine"}, "Severity": {"High"}, "Template": {template}})
	}
	grants := func() []string {
		perms, err := app.db.GetUserPermissions("manager")
		require.NoError(t, err)
		return perms
	}

	// a case that is not a template can not be copied
	assert.Equal(t, http.StatusOK, do("manager", http.MethodGet, "/cases/new", nil))
	assert.Equal(t, http.StatusNotFound, create("B"))
	assert.Equal(t, http.StatusNotFound, create("missing"))
	assert.Empty(t, grants())

	// the creator can work on the new case
	require.Equal(t, http.StatusSeeOther, create("T"))
	require.Len(t, grants(), 1)
	cid := grants()[0]
	notes, err := app.db.ListNotes(cid)
	require.NoError(t, err)
	assert.Len(t, notes, 1)
	summary, acl := "/cases/"+cid+"/summary/", "/settings/cases/"+cid+"/acl"
	assert.Equal(t, http.StatusOK, do("manager", http.MethodGet, summary, nil))
	assert.Equal(t, http.StatusForbidden, do("lonely", http.MethodGet, summary, nil))

	// and manage its access, but not drop their own
	assert.Equal(t, http.StatusOK, do("manager", http.MethodGet, acl, nil))
	assert.Equal(t, http.StatusSeeOther, do("manager", http.MethodPost, acl, url.Values{"Users": {"lonely"}}))
	assert.Equal(t, http.StatusOK, do("lonely", http.MethodGet, summary, nil))
	assert.Equal(t, http.StatusForbidden, do("lonely", http.MethodGet, acl, nil))
	assert.Equal(t, http.StatusSeeOther, do("manager", http.MethodPost, acl, nil))
	assert.Equal(t, http.StatusForbidden, do("lonely", http.MethodGet, summary, nil))
	assert.Equal(t, http.StatusOK, do("manager", http.MethodGet, summary, nil))

	// everything else stays closed
	assert.Equal(t, http.StatusForbidden, do("manager", http.MethodPost, "/settings/cases/A/acl", url.Values{"Users": {"manager"}}))
	for _, path := range []string{"/cases/A/summary/", "/settings/cases/A/acl", "/settings/", "/settings/users/", "/cases/import/csv"} {
		assert.Equal(t, http.StatusForbidden, do("manager", http.MethodGet, path, nil), path)
	}
	assert.Equal(t, http.StatusForbidden, do("manager", http.MethodDelete, "/cases/"+cid+"?confirm=yes", nil))

	assert.Contains(t, app.mcp(t, app.key(t, model.APIKeyTypeMCP, "manager")).tools(), "create_case")
}

func TestProfileMenu(t *testing.T) {
	app := newTestApp(t)
	for uid, want := range map[string][]string{
		"admin":  {"Ada Admin", "ada", "Administrator"},
		"user":   {"Uma User", "uma", "User"},
		"reader": {"Rita Reader", "rita", "Read-Only"},
	} {
		code, page := app.do(t, http.MethodGet, "/cases/", "", "", http.Header{"Cookie": {app.cookie(t, uid).String()}})
		require.Equal(t, http.StatusOK, code, uid)

		start := strings.Index(page, "<aside")
		end := strings.Index(page, "</aside>")
		require.True(t, start >= 0 && end > start)
		sidebar := page[start:end]
		before, menu, found := strings.Cut(sidebar, "data-profile-menu")
		require.True(t, found)

		pos := 0
		for _, s := range append(want, "Password", "MCP Keys", "Theme", "Sign out") {
			i := strings.Index(menu[pos:], s)
			require.GreaterOrEqual(t, i, 0, "%s: %q missing or out of order", uid, s)
			pos += i + len(s)
		}
		for _, s := range []string{"Password", "MCP Keys", "Theme", "Sign out"} {
			assert.NotContains(t, before, s, uid)
		}
		assert.Equal(t, uid == "admin", strings.Contains(before, `href="/settings/"`), uid)
	}
}

func TestCaseListJSON(t *testing.T) {
	app := newTestApp(t)
	for uid, want := range map[string]int{"admin": 2, "user": 1, "reader": 1, "lonely": 0} {
		code, body := app.do(t, http.MethodGet, "/cases/", "", "", http.Header{
			"Cookie": {app.cookie(t, uid).String()}, "Accept": {"application/json"},
		})
		require.Equal(t, http.StatusOK, code)
		list := []model.Case{}
		require.NoError(t, json.Unmarshal([]byte(body), &list))
		assert.Len(t, list, want, uid)
	}
}
