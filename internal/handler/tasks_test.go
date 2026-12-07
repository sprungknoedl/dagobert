package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/sprungknoedl/dagobert/internal/auth"
	"github.com/sprungknoedl/dagobert/internal/model"
)

func postTaskSave(h *Handler, cid, owner string) *httptest.ResponseRecorder {
	form := url.Values{
		"Type":    {"Analysis"},
		"Task":    {"Review logs"},
		"OwnerID": {owner},
	}
	r := httptest.NewRequest(http.MethodPost, "/cases/"+cid+"/tasks/new", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.SetPathValue("cid", cid)
	r.SetPathValue("id", "new")
	rec := httptest.NewRecorder()
	h.TaskSave(rec, r)
	return rec
}

func TestTaskSaveRejectsInvalidOwner(t *testing.T) {
	db := setupArchiveDB(t)
	kase := model.Case{ID: "case01", Name: "Operation Test"}
	if err := db.SaveCase(kase); err != nil {
		t.Fatal(err)
	}
	h := &Handler{Store: db, ACL: auth.NewACL(db)}

	t.Run("unknown user id", func(t *testing.T) {
		rec := postTaskSave(h, kase.ID, "does-not-exist")
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("got status %d, want 422; body: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("builtin user id", func(t *testing.T) {
		rec := postTaskSave(h, kase.ID, model.SystemUser.ID)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("got status %d, want 422; body: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("real non-builtin user id is accepted", func(t *testing.T) {
		user := model.User{ID: "u1", Name: "Analyst", Login: "analyst"}
		if err := db.SaveUser(user); err != nil {
			t.Fatal(err)
		}

		rec := postTaskSave(h, kase.ID, user.ID)
		if rec.Code != http.StatusSeeOther {
			t.Fatalf("got status %d, want 303; body: %s", rec.Code, rec.Body.String())
		}

		list, err := db.ListTasks(kase.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(list) != 1 || list[0].OwnerID == nil || *list[0].OwnerID != user.ID {
			t.Errorf("got tasks %+v, want one task owned by %s", list, user.ID)
		}
	})

	t.Run("empty owner stores unassigned", func(t *testing.T) {
		rec := postTaskSave(h, kase.ID, "")
		if rec.Code != http.StatusSeeOther {
			t.Fatalf("got status %d, want 303; body: %s", rec.Code, rec.Body.String())
		}
	})
}

func TestTaskImportResolvesOwnerByLogin(t *testing.T) {
	db := setupArchiveDB(t)
	kase := seedCase(t, db)
	if err := db.SaveUser(model.User{ID: "u1", Name: "Analyst", Login: "analyst"}); err != nil {
		t.Fatal(err)
	}

	h := &Handler{Store: db}
	body := "ID,Type,Task,Done,Owner,Due Date,Custom,Timer\n" +
		"t1,Analysis,Known owner,false,analyst,2024-01-01T00:00:00Z,,false\n" +
		"t2,Analysis,Unknown owner,false,nobody,2024-01-01T00:00:00Z,,false\n" +
		"t3,Analysis,No owner,false,,2024-01-01T00:00:00Z,,false\n"
	r := newGenericCSVImportRequest(t, "/cases/{cid}/tasks/import/csv", kase.ID, body)
	rec := httptest.NewRecorder()
	h.TaskImport(rec, r)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, want 303; body: %s", rec.Code, rec.Body.String())
	}

	list, err := db.ListTasks(kase.ID)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]model.Task{}
	for _, task := range list {
		byID[task.ID] = task
	}

	if got := byID["t1"].OwnerID; got == nil || *got != "u1" {
		t.Errorf("t1 owner = %v, want u1", got)
	}
	if got := byID["t2"].OwnerID; got != nil {
		t.Errorf("t2 owner = %v, want unassigned (unknown login must not fail the row)", *got)
	}
	if got := byID["t3"].OwnerID; got != nil {
		t.Errorf("t3 owner = %v, want unassigned (empty login must not fail the row)", *got)
	}
}

func TestTaskListJSONIncludesOwner(t *testing.T) {
	db := setupArchiveDB(t)
	kase := model.Case{ID: "case01", Name: "Operation Test"}
	if err := db.SaveCase(kase); err != nil {
		t.Fatal(err)
	}
	owner := model.User{ID: "u1", Name: "Analyst", Login: "analyst"}
	if err := db.SaveUser(owner); err != nil {
		t.Fatal(err)
	}
	task := model.Task{ID: "t1", CaseID: kase.ID, Type: "Analysis", Task: "Review", OwnerID: &owner.ID}
	if err := db.SaveTask(kase.ID, task); err != nil {
		t.Fatal(err)
	}

	h := &Handler{Store: db}
	r := httptest.NewRequest(http.MethodGet, "/cases/"+kase.ID+"/tasks/", nil)
	r.Header.Set("Accept", "application/json")
	r.SetPathValue("cid", kase.ID)
	rec := httptest.NewRecorder()
	h.TaskList(rec, r)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", rec.Code, rec.Body.String())
	}

	var got []model.Task
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d tasks, want 1", len(got))
	}
	if got[0].Owner.ID != owner.ID || got[0].Owner.Name != owner.Name {
		t.Errorf("got owner %+v, want ID=%s Name=%s", got[0].Owner, owner.ID, owner.Name)
	}
}

func TestTaskListRendersOwner(t *testing.T) {
	db := setupArchiveDB(t)
	kase := seedCase(t, db)
	owner := model.User{ID: "u1", Name: "Analyst Jane", Login: "analyst"}
	if err := db.SaveUser(owner); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveTask(kase.ID, model.Task{ID: "t1", CaseID: kase.ID, Type: "Analysis", Task: "Owned task", OwnerID: &owner.ID}); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveTask(kase.ID, model.Task{ID: "t2", CaseID: kase.ID, Type: "Analysis", Task: "Unassigned task"}); err != nil {
		t.Fatal(err)
	}

	h := &Handler{Store: db, ACL: auth.NewACL(db)}
	r := httptest.NewRequest(http.MethodGet, "/cases/"+kase.ID+"/tasks/", nil)
	r.SetPathValue("cid", kase.ID)
	rec := httptest.NewRecorder()
	h.TaskList(rec, r)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, owner.Name) {
		t.Errorf("response missing owner name %q", owner.Name)
	}
}

func TestTaskEditOwnerOptions(t *testing.T) {
	db := setupArchiveDB(t)
	kase := seedCase(t, db)
	if err := db.SaveUser(model.User{ID: "u1", Name: "Analyst Jane", Login: "analyst"}); err != nil {
		t.Fatal(err)
	}

	h := &Handler{Store: db, ACL: auth.NewACL(db)}
	r := httptest.NewRequest(http.MethodGet, "/cases/"+kase.ID+"/tasks/new", nil)
	r.SetPathValue("cid", kase.ID)
	r.SetPathValue("id", "new")
	rec := httptest.NewRecorder()
	h.TaskEdit(rec, r)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "Unassigned") {
		t.Error("owner select missing the Unassigned option")
	}
	if !strings.Contains(body, "Analyst Jane") {
		t.Error("owner select missing the assignable user")
	}
	for _, builtin := range []model.User{model.SystemUser, model.DonaldUser, model.McpUser} {
		if strings.Contains(body, builtin.Name) {
			t.Errorf("owner select must not offer builtin user %q", builtin.Name)
		}
	}
}

func TestTaskList_DeadlineBar(t *testing.T) {
	db := setupArchiveDB(t)
	kase := seedCase(t, db)
	in := func(d time.Duration) model.Time { return model.Time(time.Now().Add(d)) }
	for _, task := range []model.Task{
		{ID: "t1", Task: "Timer 1", Timer: true, DateDue: in(1 * time.Hour)},
		{ID: "t2", Task: "Timer 2", Timer: true, DateDue: in(2 * time.Hour)},
		{ID: "t3", Task: "Timer 3", Timer: true, DateDue: in(3 * time.Hour)},
		{ID: "t4", Task: "Timer 4", Timer: true, DateDue: in(4 * time.Hour)},
		{ID: "t5", Task: "Timer 5", Timer: true, DateDue: in(-5 * time.Hour)},
		{ID: "done", Task: "Timer done", Timer: true, Done: true, DateDue: in(time.Hour)},
		{ID: "nodue", Task: "Timer no due", Timer: true},
		{ID: "plain", Task: "Plain task", DateDue: in(time.Hour)},
	} {
		task.Type = "Analysis"
		if err := db.SaveTask(kase.ID, task); err != nil {
			t.Fatal(err)
		}
	}

	h := &Handler{Store: db, ACL: auth.NewACL(db), TimerWarning: 24 * time.Hour, TimerDanger: time.Hour}
	r := httptest.NewRequest(http.MethodGet, "/cases/"+kase.ID+"/tasks/", nil)
	r.SetPathValue("cid", kase.ID)
	rec := httptest.NewRecorder()
	h.TaskList(rec, r)

	body := rec.Body.String()
	bar := body[strings.Index(body, `id="deadlines"`):]
	bar = bar[:strings.Index(bar, `class="fab"`)]
	if got := strings.Count(bar, "data-deadline="); got != 3 {
		t.Fatalf("bar has %d chips, want 3:\n%s", got, bar)
	}
	if !strings.Contains(bar, ">+2</a>") || !strings.Contains(bar, `href="/cases/`+kase.ID+`/tasks/"`) {
		t.Errorf("bar is missing the +2 link to the tasks page:\n%s", bar)
	}
	// nearest deadline (the overdue one) comes last, next to the quick-add button
	last := strings.LastIndex(bar, "Timer ")
	if !strings.HasPrefix(bar[last:], "Timer 5") {
		t.Errorf("last chip = %.8q, want Timer 5", bar[last:])
	}
	for _, hidden := range []string{"Timer 4", "Timer done", "Timer no due", "Plain task"} {
		if strings.Contains(bar, hidden) {
			t.Errorf("bar must not contain %q", hidden)
		}
	}
}

func TestTaskTimerRoundtrip(t *testing.T) {
	db := setupArchiveDB(t)
	kase := seedCase(t, db)
	task := model.Task{ID: "t1", Type: "Analysis", Task: "GDPR notification", Timer: true}
	if err := db.SaveTask(kase.ID, task); err != nil {
		t.Fatal(err)
	}

	h := &Handler{Store: db}
	er := httptest.NewRequest(http.MethodGet, "/export", nil)
	er.SetPathValue("cid", kase.ID)
	erec := httptest.NewRecorder()
	h.TaskExport(erec, er)

	if err := db.DeleteTask(kase.ID, task.ID); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	h.TaskImport(rec, newGenericCSVImportRequest(t, "/cases/{cid}/tasks/import/csv", kase.ID, erec.Body.String()))
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("import status = %d, want 303; body: %s", rec.Code, rec.Body.String())
	}

	got, err := db.GetTask(kase.ID, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Timer {
		t.Error("timer flag lost in CSV round trip")
	}
}

func TestCloneCaseContentsKeepsTimer(t *testing.T) {
	db := setupArchiveDB(t)
	tmpl := model.Case{ID: "tmpl01", Name: "Template", IsTemplate: true}
	if err := db.SaveCase(tmpl); err != nil {
		t.Fatal(err)
	}
	src := model.Task{ID: "t1", Type: "Analysis", Task: "NIS2 early warning", Timer: true, DateDue: model.Time(time.Now())}
	if err := db.SaveTask(tmpl.ID, src); err != nil {
		t.Fatal(err)
	}

	dst, err := db.CloneCaseContents(tmpl.ID, model.Case{ID: "case02", Name: "Incident"})
	if err != nil {
		t.Fatal(err)
	}
	list, err := db.ListTasks(dst.ID)
	if err != nil || len(list) != 1 {
		t.Fatalf("got %v, %v; want one task", list, err)
	}
	if !list[0].Timer || !list[0].DateDue.IsZero() {
		t.Errorf("cloned task timer = %v, due zero = %v; want true, true", list[0].Timer, list[0].DateDue.IsZero())
	}
}

func TestTimerThresholds(t *testing.T) {
	env := func(warning, danger string) func(string) string {
		return func(k string) string {
			return map[string]string{"DAGOBERT_TIMER_WARNING": warning, "DAGOBERT_TIMER_DANGER": danger}[k]
		}
	}

	warning, danger, err := timerThresholds(env("", ""))
	if err != nil || warning != 24*time.Hour || danger != time.Hour {
		t.Errorf("defaults = %v, %v, %v; want 24h, 1h, nil", warning, danger, err)
	}
	for name, args := range map[string][2]string{
		"unparseable warning": {"soon", ""},
		"unparseable danger":  {"", "1 hour"},
		"danger equals warn":  {"1h", "1h"},
		"danger above warn":   {"1h", "2h"},
	} {
		if _, _, err := timerThresholds(env(args[0], args[1])); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}
