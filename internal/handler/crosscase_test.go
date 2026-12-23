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

	"github.com/alexedwards/scs/v2"
	"github.com/sprungknoedl/dagobert/internal/auth"
	"github.com/sprungknoedl/dagobert/internal/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type crossCaseKind struct {
	name   string
	fields map[string]string // a valid record without IDs
	label  string            // the field used to tell records apart
	save   func(db *model.Store, cid, id, label string) error
	list   func(db *model.Store, cid string) (map[string]string, error) // id -> label
}

func labels[T any](list []T, err error, pair func(T) (string, string)) (map[string]string, error) {
	out := map[string]string{}
	for _, obj := range list {
		id, label := pair(obj)
		out[id] = label
	}
	return out, err
}

var crossCaseKinds = []crossCaseKind{
	{
		name:   "events",
		fields: map[string]string{"Time": "2026-01-02T03:04:05Z", "Type": "Other"},
		label:  "Event",
		save: func(db *model.Store, cid, id, label string) error {
			return db.SaveEvent(cid, model.Event{ID: id, Type: "Other", Event: label}, true)
		},
		list: func(db *model.Store, cid string) (map[string]string, error) {
			list, err := db.ListEvents(cid)
			return labels(list, err, func(o model.Event) (string, string) { return o.ID, o.Event })
		},
	},
	{
		name:   "assets",
		fields: map[string]string{"Status": "Under investigation", "Type": "Other"},
		label:  "Name",
		save: func(db *model.Store, cid, id, label string) error {
			return db.SaveAsset(cid, model.Asset{ID: id, Name: label})
		},
		list: func(db *model.Store, cid string) (map[string]string, error) {
			list, err := db.ListAssets(cid)
			return labels(list, err, func(o model.Asset) (string, string) { return o.ID, o.Name })
		},
	},
	{
		name:   "indicators",
		fields: map[string]string{"Status": "Under investigation", "Type": "Other", "TLP": "TLP:RED"},
		label:  "Value",
		save: func(db *model.Store, cid, id, label string) error {
			return db.SaveIndicator(cid, model.Indicator{ID: id, Value: label}, true)
		},
		list: func(db *model.Store, cid string) (map[string]string, error) {
			list, err := db.ListIndicators(cid)
			return labels(list, err, func(o model.Indicator) (string, string) { return o.ID, o.Value })
		},
	},
	{
		name:   "malware",
		fields: map[string]string{"Status": "Suspicious", "Hash": "abc123"},
		label:  "Path",
		save: func(db *model.Store, cid, id, label string) error {
			return db.SaveMalware(cid, model.Malware{ID: id, Path: label, Hash: "abc123"})
		},
		list: func(db *model.Store, cid string) (map[string]string, error) {
			list, err := db.ListMalware(cid)
			return labels(list, err, func(o model.Malware) (string, string) { return o.ID, o.Path })
		},
	},
	{
		name:   "tasks",
		fields: map[string]string{"Type": "Analysis"},
		label:  "Task",
		save: func(db *model.Store, cid, id, label string) error {
			return db.SaveTask(cid, model.Task{ID: id, Type: "Analysis", Task: label})
		},
		list: func(db *model.Store, cid string) (map[string]string, error) {
			list, err := db.ListTasks(cid)
			return labels(list, err, func(o model.Task) (string, string) { return o.ID, o.Task })
		},
	},
	{
		name:   "notes",
		fields: map[string]string{"Category": "General"},
		label:  "Title",
		save: func(db *model.Store, cid, id, label string) error {
			return db.SaveNote(cid, model.Note{ID: id, Title: label})
		},
		list: func(db *model.Store, cid string) (map[string]string, error) {
			list, err := db.ListNotes(cid)
			return labels(list, err, func(o model.Note) (string, string) { return o.ID, o.Title })
		},
	},
}

// setupCrossCase serves the save routes behind the real permission check, as a
// User who only has access to case A.
func setupCrossCase(t *testing.T) (*model.Store, http.Handler) {
	t.Helper()
	db := setupArchiveDB(t)
	require.NoError(t, db.SaveCase(model.Case{ID: "A", Name: "Case A"}))
	require.NoError(t, db.SaveCase(model.Case{ID: "B", Name: "Case B"}))
	user := model.User{ID: "u1", Name: "Analyst", Login: "analyst", Role: "User"}
	require.NoError(t, db.SaveUser(user))

	acl := auth.NewACL(db)
	require.NoError(t, acl.SaveUserPermissions(user.ID, user.Role, []string{"A"}))

	session := scs.New()
	a, err := auth.New(db, acl, session)
	require.NoError(t, err)

	h := &Handler{Store: db, ACL: acl}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /cases/{cid}/events/{id}", h.EventSave)
	mux.HandleFunc("POST /cases/{cid}/assets/{id}", h.AssetSave)
	mux.HandleFunc("POST /cases/{cid}/indicators/{id}", h.IndicatorSave)
	mux.HandleFunc("POST /cases/{cid}/malware/{id}", h.MalwareSave)
	mux.HandleFunc("POST /cases/{cid}/tasks/{id}", h.TaskSave)
	mux.HandleFunc("POST /cases/{cid}/notes/{id}", h.NoteSave)

	secured := a.LoadUser(acl.Protect(mux))
	return db, session.LoadAndSave(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		session.Put(r.Context(), auth.SessionUserID, user.ID)
		secured.ServeHTTP(w, r)
	}))
}

func postRecord(t *testing.T, srv http.Handler, asJSON bool, path string, fields map[string]string) int {
	t.Helper()
	var r *http.Request
	if asJSON {
		body, err := json.Marshal(fields)
		require.NoError(t, err)
		r = httptest.NewRequest(http.MethodPost, path, strings.NewReader(string(body)))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json")
	} else {
		form := url.Values{}
		for k, v := range fields {
			form.Set(k, v)
		}
		r = httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, r)
	return rec.Code
}

func TestCrossCaseSave(t *testing.T) {
	for _, kind := range crossCaseKinds {
		for encoding, asJSON := range map[string]bool{"json": true, "form": false} {
			t.Run(kind.name+"/"+encoding, func(t *testing.T) {
				db, srv := setupCrossCase(t)
				require.NoError(t, kind.save(db, "A", "a1", "first"))
				require.NoError(t, kind.save(db, "A", "a2", "second"))
				require.NoError(t, kind.save(db, "B", "b1", "foreign"))

				post := func(cid, id, label string, ids ...string) int {
					fields := map[string]string{kind.label: label}
					maps.Copy(fields, kind.fields)
					for i := 0; i < len(ids); i += 2 {
						fields[ids[i]] = ids[i+1]
					}
					return postRecord(t, srv, asJSON, "/cases/"+cid+"/"+kind.name+"/"+id, fields)
				}
				list := func(cid string) map[string]string {
					out, err := kind.list(db, cid)
					require.NoError(t, err)
					return out
				}
				untouched := map[string]string{"b1": "foreign"}

				assert.Equal(t, http.StatusForbidden, post("B", "new", "denied"))
				assert.Equal(t, untouched, list("B"))

				assert.Less(t, post("A", "new", "body-case", "CaseID", "B"), 400)
				assert.Contains(t, values(list("A")), "body-case")
				assert.Equal(t, untouched, list("B"))

				for _, id := range []string{"a1", "b1", "chosen"} {
					assert.Less(t, post("A", "new", "body-id-"+id, "ID", id), 400)
					assert.Contains(t, values(list("A")), "body-id-"+id)
				}
				assert.Equal(t, "first", list("A")["a1"])
				assert.NotContains(t, list("A"), "chosen")
				assert.Equal(t, untouched, list("B"))

				assert.GreaterOrEqual(t, post("A", "b1", "hijack", "CaseID", "B"), 400)
				assert.Equal(t, untouched, list("B"))

				assert.Less(t, post("A", "a1", "updated", "ID", "a2"), 400)
				assert.Equal(t, "updated", list("A")["a1"])
				assert.Equal(t, "second", list("A")["a2"])
			})
		}
	}
}

func values(m map[string]string) []string {
	out := []string{}
	for _, v := range m {
		out = append(out, v)
	}
	return out
}

// TestCrossCaseEventLinks checks that assets and indicators created along with
// an event land in the URL's case.
func TestCrossCaseEventLinks(t *testing.T) {
	for encoding, asJSON := range map[string]bool{"json": true, "form": false} {
		t.Run(encoding, func(t *testing.T) {
			db, srv := setupCrossCase(t)

			fields := map[string]string{
				"Time": "2026-01-02T03:04:05Z", "Type": "Other", "Event": "login", "CaseID": "B",
			}
			var code int
			if asJSON {
				r := newJSONRequest(t, "/cases/A/events/new", map[string]any{
					"Time": fields["Time"], "Type": "Other", "Event": "login", "CaseID": "B",
					"Assets": []string{"host1"}, "Indicators": []string{"evil.example"},
				})
				rec := httptest.NewRecorder()
				srv.ServeHTTP(rec, r)
				code = rec.Code
			} else {
				fields["Assets"], fields["Indicators"] = "host1", "evil.example"
				code = postRecord(t, srv, false, "/cases/A/events/new", fields)
			}
			assert.Less(t, code, 400)

			for cid, want := range map[string]int{"A": 1, "B": 0} {
				assets, err := db.ListAssets(cid)
				require.NoError(t, err)
				assert.Len(t, assets, want, "assets of case "+cid)
				indicators, err := db.ListIndicators(cid)
				require.NoError(t, err)
				assert.Len(t, indicators, want, "indicators of case "+cid)
			}
		})
	}
}

// TestCrossCaseEncodedPath checks that an encoded slash cannot make the
// permission check and the router see different cases.
func TestCrossCaseEncodedPath(t *testing.T) {
	t.Chdir(t.TempDir()) // uploads go to the relative data directory
	_, srv := setupCrossCase(t)

	for _, cid := range []string{"A%2F..%2FB", "A%2f..%2fB", "A%2F%2E%2E%2FB", "A%2FB"} {
		body := &bytes.Buffer{}
		form := multipart.NewWriter(body)
		for k, v := range map[string]string{"Path": "x.exe", "Hash": "abc123", "Status": "Suspicious"} {
			require.NoError(t, form.WriteField(k, v))
		}
		file, err := form.CreateFormFile("File", "x.exe")
		require.NoError(t, err)
		_, err = file.Write([]byte("sample"))
		require.NoError(t, err)
		require.NoError(t, form.Close())

		r := httptest.NewRequest(http.MethodPost, "/cases/"+cid+"/malware/new", body)
		r.Header.Set("Content-Type", form.FormDataContentType())
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, r)
		assert.Equal(t, http.StatusForbidden, rec.Code, cid)
		assert.NoDirExists(t, "data/malware", cid)
	}
}
