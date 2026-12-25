package handler

import (
	"cmp"
	"encoding/csv"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sprungknoedl/dagobert/internal/model"
	"github.com/sprungknoedl/dagobert/internal/modules"
	"github.com/sprungknoedl/dagobert/internal/views"
	"github.com/sprungknoedl/dagobert/pkg/fp"
	"github.com/sprungknoedl/dagobert/pkg/valid"
)

var caseCSV = views.CSVSpec{
	Columns: []string{"ID", "Name", "Severity", "Classification", "Closed", "Outcome", "Summary", "Opened", "Closed at", "Custom"},
	Sample:  []string{"", "Sample Case", "High", "Phishing", "false", "", "A fictional case created from the CSV import sample.", "2024-01-01", "", ""},
}

// fetchSketches loads the sketches for the case form. It reports whether the
// sketch dropdown should be shown at all (Timesketch is configured) and a
// warning when the configured instance can not be queried.
func (h *Handler) fetchSketches(r *http.Request) views.SketchInfo {
	if !h.Timesketch.Configured() {
		return views.SketchInfo{}
	}

	sketches, err := h.Timesketch.ListSketches(r.Context())
	if err != nil {
		return views.SketchInfo{Show: true, Warning: "Failed to fetch sketches from Timesketch: " + err.Error()}
	}
	return views.SketchInfo{Show: true, Sketches: sketches}
}

func (h *Handler) CaseList(w http.ResponseWriter, r *http.Request) {
	list, err := h.Store.ListCasesWithAssignees()
	if err != nil {
		Err(w, r, err)
		return
	}

	// the page hides inaccessible cases itself, JSON clients get the filtered list
	if wantsJSON(r) {
		allowed, err := h.ACL.UserEnforcer(GetUser(r).ID)
		if err != nil {
			Err(w, r, err)
			return
		}
		list = fp.Filter(list, func(c model.Case) bool {
			ok, err := allowed("GET", "/cases/"+c.ID+"/summary/")
			return err == nil && ok
		})
	}

	Render(w, r, http.StatusOK, views.CasesMany(h.Env(r), list), list)
}

// assignableUsers lists the users an "Assignees" multi-select may offer: any
// non-builtin user, regardless of role or case access — assignment is
// independent from the ACL.
func assignableUsers(store *model.Store) ([]model.User, error) {
	users, err := store.ListUsers()
	if err != nil {
		return nil, err
	}
	return fp.Filter(users, func(u model.User) bool { return !u.Builtin() }), nil
}

// resolveAssignees validates that every submitted id names an existing,
// non-builtin user (an id for a deleted or builtin user fails rather than
// being silently dropped) and returns the matching records.
func resolveAssignees(users []model.User, ids []string) ([]model.User, error) {
	byID := make(map[string]model.User, len(users))
	for _, u := range users {
		byID[u.ID] = u
	}

	assignees := make([]model.User, 0, len(ids))
	for _, id := range ids {
		u, ok := byID[id]
		if !ok {
			return nil, valid.ValidationError{"Assignees": valid.Condition{Name: "Assignees", Invalid: true, Message: "Invalid user."}}
		}
		assignees = append(assignees, u)
	}
	return assignees, nil
}

func (h *Handler) CaseExport(w http.ResponseWriter, r *http.Request) {
	list, err := h.Store.ListCases()
	if err != nil {
		Err(w, r, err)
		return
	}

	filename := fmt.Sprintf("%s - Cases.csv", time.Now().Format("20060102"))
	w.Header().Set("Content-Disposition", "attachment; filename=\""+filename+"\"")
	w.WriteHeader(http.StatusOK)

	cw := csv.NewWriter(w)
	cw.Write(caseCSV.Columns)
	for _, e := range list {
		openedAt := fp.If(!e.OpenedAt.IsZero(), e.OpenedAt.Format("2006-01-02"), "")
		closedAt := fp.If(!e.ClosedAt.IsZero(), e.ClosedAt.Format("2006-01-02"), "")
		cw.Write([]string{
			e.ID,
			e.Name,
			e.Severity,
			e.Classification,
			strconv.FormatBool(e.Closed),
			e.Outcome,
			e.Summary,
			openedAt,
			closedAt,
			e.Custom.JSON(),
		})
	}

	cw.Flush()
	if err := cw.Error(); err != nil {
		slog.Error("failed to write case export csv", "err", err, "raddr", r.RemoteAddr)
	}
}

func (h *Handler) CaseImport(w http.ResponseWriter, r *http.Request) {
	uri := "/"
	ImportCSV(h.Store, w, r, uri, caseCSV, func(tx *model.Store, rec []string) error {
		closed, err := strconv.ParseBool(cmp.Or(rec[4], "false"))
		if err != nil {
			return valid.ValidationError{"Closed": valid.Condition{Name: "Closed", Invalid: true, Message: err.Error()}}
		}

		var custom model.Custom
		if err = custom.Scan(rec[9]); err != nil {
			return valid.ValidationError{"Custom": valid.Condition{Name: "Custom", Invalid: true, Message: err.Error()}}
		}

		var openedAt, closedAt model.Date
		if rec[7] != "" {
			t, err := time.Parse("2006-01-02", rec[7])
			if err != nil {
				return valid.ValidationError{"OpenedAt": valid.Condition{Name: "OpenedAt", Invalid: true, Message: err.Error()}}
			}
			openedAt = model.Date(t)
		}
		if rec[8] != "" {
			t, err := time.Parse("2006-01-02", rec[8])
			if err != nil {
				return valid.ValidationError{"ClosedAt": valid.Condition{Name: "ClosedAt", Invalid: true, Message: err.Error()}}
			}
			closedAt = model.Date(t)
		}

		if openedAt.IsZero() {
			openedAt = model.Date(time.Now())
		}
		if closed && closedAt.IsZero() {
			closedAt = model.Date(time.Now())
		} else if !closed {
			closedAt = model.Date{}
		}

		obj := model.Case{
			ID:             fp.If(rec[0] == "", fp.Random(10), rec[0]),
			Name:           rec[1],
			Severity:       rec[2],
			Classification: rec[3],
			Closed:         closed,
			Outcome:        rec[5],
			Summary:        rec[6],
			Custom:         custom,
			OpenedAt:       openedAt,
			ClosedAt:       closedAt,
		}

		return tx.SaveCase(obj)
	})
}

func (h *Handler) CaseEdit(w http.ResponseWriter, r *http.Request) {
	cid := cmp.Or(r.PathValue("cid"), "new")
	obj := model.Case{ID: cid}

	// the "create from template" dropdown is only offered on the new-case form;
	// each template carries its defaults inline so the form fills client-side
	var templates []model.Case
	if cid == "new" {
		var err error
		templates, err = h.Store.ListTemplates()
		if err != nil {
			Err(w, r, err)
			return
		}
	} else {
		var err error
		obj, err = h.Store.GetCaseWithAssignees(cid)
		if errors.Is(err, model.ErrNotFound) {
			NotFound(w, r, err)
			return
		} else if err != nil {
			Err(w, r, err)
			return
		}
	}

	users, err := assignableUsers(h.Store)
	if err != nil {
		Err(w, r, err)
		return
	}

	sketches := h.fetchSketches(r)
	Render(w, r, http.StatusOK, views.CasesOne(h.Env(r), obj, valid.ValidationError{},
		views.WithTemplates(templates, ""),
		views.WithSketches(sketches),
		views.WithAssignableUsers(users)), obj)
}

// outstandingOnClose returns human-readable, count-only messages for case
// items that are still outstanding when closing a case: open tasks,
// un-triaged assets, missing classification, and missing outcome.
//
// TODO: the "still outstanding" definitions below are hardcoded against fixed
// strings/booleans; revisit once the state/rank enum metadata can drive this
// per category instead.
func outstandingOnClose(store *model.Store, dto model.Case) ([]string, error) {
	var messages []string

	tasks, err := store.ListTasks(dto.ID)
	if err != nil {
		return nil, err
	}
	open := 0
	for _, t := range tasks {
		if !t.Done {
			open++
		}
	}
	if open > 0 {
		messages = append(messages, fmt.Sprintf("%d task%s still open", open, fp.If(open == 1, "", "s")))
	}

	assets, err := store.ListAssets(dto.ID)
	if err != nil {
		return nil, err
	}
	untriaged := 0
	for _, a := range assets {
		if a.Status == "" || a.Status == "Under investigation" {
			untriaged++
		}
	}
	if untriaged > 0 {
		messages = append(messages, fmt.Sprintf("%d asset%s still under investigation", untriaged, fp.If(untriaged == 1, "", "s")))
	}

	entries, err := store.ListInvestigation(dto.ID)
	if err != nil {
		return nil, err
	}
	unanswered := 0
	for _, e := range entries {
		if e.Outcome == "" {
			unanswered++
		}
	}
	if unanswered > 0 {
		messages = append(messages, fmt.Sprintf("%d investigation %s still open", unanswered, fp.If(unanswered == 1, "entry", "entries")))
	}

	if dto.Classification == "" {
		messages = append(messages, "Classification not set")
	}

	if dto.Outcome == "" {
		messages = append(messages, "Outcome not set")
	}

	return messages, nil
}

// caseRequest is the CaseSave/CaseForkSave body: assignees arrive as user
// ids, not as the []model.User the embedded Case holds.
type caseRequest struct {
	model.Case
	Assignees []string
}

func (h *Handler) CaseSave(w http.ResponseWriter, r *http.Request) {
	cid := cmp.Or(r.PathValue("cid"), "new")
	req := caseRequest{Case: model.Case{ID: cid}}
	patch := cid != "new" && isJSONBody(r)
	if patch {
		var err error
		req.Case, err = h.Store.GetCaseWithAssignees(cid)
		if errors.Is(err, model.ErrNotFound) {
			NotFound(w, r, err)
			return
		} else if err != nil {
			Err(w, r, err)
			return
		}
	}
	decodeErr := Decode(h.Store, r, &req, func(req *caseRequest, vl model.ValueLists) valid.ValidationError {
		return ValidateCase(&req.Case, vl)
	})
	dto := req.Case
	dto.ID = cid // the body must not redirect the save to a case the ACL didn't check

	users, err := assignableUsers(h.Store)
	if err != nil {
		Err(w, r, err)
		return
	}
	// a partial update without assignees keeps the stored ones
	assignees, assigneesErr := dto.Assignees, error(nil)
	if !patch || req.Assignees != nil {
		assignees, assigneesErr = resolveAssignees(users, req.Assignees)
	}

	if err := JoinV(decodeErr, assigneesErr); err != nil {
		if vr, ok := errors.AsType[valid.ValidationError](err); ok {
			sketches := h.fetchSketches(r)
			templates, _ := h.Store.ListTemplates()
			// changes to the Assignees select are lost on a validation failure
			// and the prior saved selection is shown instead, same tradeoff
			// EventSave makes for Assets/Indicators — easier than the other way.
			if dto.ID != "new" {
				if prior, perr := h.Store.GetCaseWithAssignees(dto.ID); perr == nil {
					dto.Assignees = prior.Assignees
				}
			}
			Render(w, r, http.StatusUnprocessableEntity, views.CasesOne(h.Env(r), dto, vr,
				views.WithTemplates(templates, r.FormValue("Template")),
				views.WithSketches(sketches),
				views.WithAssignableUsers(users)), vr)
			return
		}
		Warn(w, r, err)
		return
	}
	dto.Assignees = assignees

	dto.Custom = CollectCustom(r, dto.Custom)

	new := dto.ID == "new"

	// Auto-fill only fills blanks — never overwrites a value the user entered.
	// Dates are irrelevant for templates, so they're left untouched there.
	if !dto.IsTemplate {
		if new && dto.OpenedAt.IsZero() {
			dto.OpenedAt = model.Date(time.Now())
		}
		if dto.Closed {
			if dto.ClosedAt.IsZero() {
				dto.ClosedAt = model.Date(time.Now())
			}
		} else {
			dto.ClosedAt = model.Date{}
		}
	}

	// Soft-confirm on an open->closed transition when outstanding items remain.
	// The user can always override via "Close anyway" (Confirm=yes); this never
	// hard-blocks the save. JSON clients skip this entirely — like delete, an
	// explicit POST with Closed:true from a JSON client is the confirmation.
	if dto.Closed && !dto.IsTemplate && !wantsJSON(r) && r.FormValue("Confirm") != "yes" {
		wasClosed := false
		if !new {
			prior, err := h.Store.GetCase(dto.ID)
			if errors.Is(err, model.ErrNotFound) {
				NotFound(w, r, err)
				return
			} else if err != nil {
				Err(w, r, err)
				return
			}
			wasClosed = prior.Closed
		}

		if !wasClosed {
			outstanding, err := outstandingOnClose(h.Store, dto)
			if err != nil {
				Err(w, r, err)
				return
			}
			if len(outstanding) > 0 {
				sketches := h.fetchSketches(r)
				templates, _ := h.Store.ListTemplates()
				Render(w, r, http.StatusOK, views.CasesOne(h.Env(r), dto, valid.ValidationError{},
					views.WithTemplates(templates, r.FormValue("Template")),
					views.WithSketches(sketches),
					views.WithAssignableUsers(users),
					views.WithOutstanding(outstanding)), nil)
				return
			}
		}
	}

	// only templates may be copied, any other case would leak its contents
	template := r.FormValue("Template")
	if new && template != "" {
		src, err := h.Store.GetCase(template)
		if errors.Is(err, model.ErrNotFound) || (err == nil && !src.IsTemplate) {
			NotFound(w, r, model.ErrNotFound)
			return
		} else if err != nil {
			Err(w, r, err)
			return
		}
	}

	dto.ID = fp.If(new, fp.Random(10), dto.ID)
	if err := h.Store.SaveCase(dto); err != nil {
		Err(w, r, err)
		return
	}

	// administrators have access to every case without a grant
	if user := GetUser(r); new && user.Role != "Administrator" {
		if err := h.ACL.SaveCasePermissions(dto.ID, []string{user.ID}); err != nil {
			Err(w, r, err)
			return
		}
	}

	// trigger registered automation rules
	if new {
		modules.TriggerOnCaseAdded(h.Store, dto)
	} else {
		modules.TriggerOnCaseUpdated(h.Store, dto)
	}

	// instantiate from a template: copy its investigation entries, tasks and notes into the new case.
	// Only honored when creating; ignored when editing an existing case.
	if new && template != "" {
		if _, err := h.Store.CloneCaseContents(template, dto); err != nil {
			Err(w, r, err)
			return
		}
	}

	dstSummary := strings.HasSuffix(r.Referer(), "?target=summary")
	RedirectAfterSave(w, r, fp.If(dstSummary, "/cases/"+dto.ID+"/summary/", "/cases/"), dto)
}

// CaseForkEdit renders the case form pre-filled from the source case, posting
// to the fork URL. The deep copy only happens on submit (CaseForkSave).
func (h *Handler) CaseForkEdit(w http.ResponseWriter, r *http.Request) {
	cid := r.PathValue("cid")
	obj, err := h.Store.GetCase(cid)
	if errors.Is(err, model.ErrNotFound) {
		NotFound(w, r, err)
		return
	} else if err != nil {
		Err(w, r, err)
		return
	}

	obj.Name += " (copy)"
	assignable, err := assignableUsers(h.Store)
	if err != nil {
		Err(w, r, err)
		return
	}

	sketches := h.fetchSketches(r)
	Render(w, r, http.StatusOK, views.CasesOne(h.Env(r), obj, valid.ValidationError{},
		views.WithSketches(sketches),
		views.WithAssignableUsers(assignable),
		views.WithFork()), nil)
}

// CaseForkSave deep-copies the source case into a new one carrying the
// submitted metadata: all child rows via the archive round-trip (ForkCase),
// the evidence/malware files on disk, and the per-case ACL. File copy
// failures are non-fatal — the DB copy is transactional and already
// committed, so we log a warning and keep the fork.
func (h *Handler) CaseForkSave(w http.ResponseWriter, r *http.Request) {
	srcID := r.PathValue("cid")
	req := caseRequest{}
	decodeErr := Decode(h.Store, r, &req, func(req *caseRequest, vl model.ValueLists) valid.ValidationError {
		return ValidateCase(&req.Case, vl)
	})
	dto := req.Case

	assignable, err := assignableUsers(h.Store)
	if err != nil {
		Err(w, r, err)
		return
	}
	assignees, assigneesErr := resolveAssignees(assignable, req.Assignees)

	if err := JoinV(decodeErr, assigneesErr); err != nil {
		if vr, ok := errors.AsType[valid.ValidationError](err); ok {
			sketches := h.fetchSketches(r)
			Render(w, r, http.StatusUnprocessableEntity, views.CasesOne(h.Env(r), dto, vr,
				views.WithSketches(sketches),
				views.WithAssignableUsers(assignable),
				views.WithFork()), nil)
			return
		}
		Warn(w, r, err)
		return
	}
	dto.Assignees = assignees

	dto.Custom = CollectCustom(r, dto.Custom)
	dto.ID = fp.Random(10)
	obj, err := h.Store.ForkCase(srcID, dto)
	if err != nil {
		Err(w, r, err)
		return
	}

	for _, dir := range []string{"evidences", "malware"} {
		src := filepath.Join(model.DataDir, dir, srcID)
		if _, err := os.Stat(src); errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err := os.CopyFS(filepath.Join(model.DataDir, dir, obj.ID), os.DirFS(src)); err != nil {
			slog.Warn("failed to copy files for forked case", "dir", dir, "src", srcID, "dst", obj.ID, "err", err)
		}
	}

	users, err := h.Store.GetCasePermissions(srcID)
	if err != nil {
		Err(w, r, err)
		return
	}
	if err := h.ACL.SaveCasePermissions(obj.ID, users); err != nil {
		Err(w, r, err)
		return
	}

	// The fork form opens in a drawer over the source case, but the follow-up
	// page is the *new* case's summary — a location up-accept-location can't
	// express. So accept the overlay from the server (like auth/change.go)
	// with the target location; dagobert.js navigates there on acceptance.
	if mode := r.Header.Get("X-Up-Mode"); mode != "" && mode != "root" {
		w.Header().Set("X-Up-Accept-Layer", fmt.Sprintf(`{"location":%q,"toast":"Case forked."}`, "/cases/"+obj.ID+"/summary/"))
		w.WriteHeader(http.StatusOK)
		return
	}
	RedirectAfterSave(w, r, "/cases/"+obj.ID+"/summary/", nil)
}

func (h *Handler) CaseDelete(w http.ResponseWriter, r *http.Request) {
	cid := r.PathValue("cid")
	if r.URL.Query().Get("confirm") != "yes" && !wantsJSON(r) {
		uri := fmt.Sprintf("/cases/%s?confirm=yes", cid)
		Render(w, r, http.StatusOK, views.ConfirmDialog(uri), nil)
		return
	}

	if err := h.Store.DeleteCase(cid); err != nil {
		Err(w, r, err)
		return
	}

	// The case row is already gone; a cleanup failure here would only leave
	// orphaned files or policies, not corrupt anything, so log rather than fail
	// a delete that already succeeded.
	if err := h.ACL.SaveCasePermissions(cid, nil); err != nil {
		slog.Warn("failed to remove case policies", "err", err, "case", cid)
	}
	if err := os.RemoveAll(filepath.Join(model.DataDir, "evidences", cid)); err != nil {
		slog.Warn("failed to remove case evidence directory", "err", err, "case", cid)
	}
	if err := os.RemoveAll(filepath.Join(model.DataDir, "malware", cid)); err != nil {
		slog.Warn("failed to remove case malware directory", "err", err, "case", cid)
	}

	if wantsJSON(r) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// canManageACL reports whether the user can write to the case. The route policy
// of Case Managers covers the ACL of every case.
func (h *Handler) canManageACL(r *http.Request, cid string) bool {
	return h.ACL.Allowed(GetUser(r).ID, "/cases/"+cid+"/edit", http.MethodPost)
}

func (h *Handler) CaseEditACL(w http.ResponseWriter, r *http.Request) {
	cid := r.PathValue("cid")
	if !h.canManageACL(r, cid) {
		Forbidden(w, r)
		return
	}

	obj, err := h.Store.GetCase(cid)
	if errors.Is(err, model.ErrNotFound) {
		NotFound(w, r, err)
		return
	} else if err != nil {
		Err(w, r, err)
		return
	}

	users, err := h.Store.ListUsers()
	if err != nil {
		Err(w, r, err)
		return
	}
	users = fp.Filter(users, func(u model.User) bool { return u.Role != "Administrator" && !u.Builtin() })

	perms, err := h.Store.GetCasePermissions(cid)
	if err != nil {
		Err(w, r, err)
		return
	}

	Render(w, r, http.StatusOK, views.CasesACL(h.Env(r), obj, users, perms), nil)
}

func (h *Handler) CaseSaveACL(w http.ResponseWriter, r *http.Request) {
	cid := r.PathValue("cid")
	if !h.canManageACL(r, cid) {
		Forbidden(w, r)
		return
	}

	obj, err := h.Store.GetCase(cid)
	if errors.Is(err, model.ErrNotFound) {
		NotFound(w, r, err)
		return
	} else if err != nil {
		Err(w, r, err)
		return
	}

	form := struct{ Users []string }{}
	if err := Decode(h.Store, r, &form, nil); err != nil {
		Warn(w, r, err)
		return
	}

	for _, uid := range form.Users {
		if (&model.User{ID: uid}).Builtin() {
			Warn(w, r, model.ErrUserProtected)
			return
		}
	}

	// saving replaces all grants, so keep users from locking themselves out
	if user := GetUser(r); user.Role != "Administrator" && !slices.Contains(form.Users, user.ID) {
		form.Users = append(form.Users, user.ID)
	}

	if err := h.ACL.SaveCasePermissions(obj.ID, form.Users); err != nil {
		Err(w, r, err)
		return
	}

	RedirectAfterSave(w, r, "/cases/", nil)
}

// Switch renders the quick case-switcher popup: the cases the user can access,
// excluding the current case and template cases, optionally narrowed by search.
// The incoming `to` section suffix is re-validated so it can't inject a path.
func (h *Handler) CaseSwitch(w http.ResponseWriter, r *http.Request) {
	from := r.URL.Query().Get("from")
	to := views.ValidSection(r.URL.Query().Get("to"))
	search := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("search")))

	list, err := h.Store.ListCases()
	if err != nil {
		Err(w, r, err)
		return
	}

	env := h.Env(r)
	cases := fp.Filter(list, func(c model.Case) bool {
		if c.ID == from || c.IsTemplate {
			return false
		}
		if _, ok := env.Allowed("GET", "/cases/"+c.ID+"/summary/"); !ok {
			return false
		}
		if search != "" {
			return strings.Contains(strings.ToLower(c.Name), search) ||
				strings.Contains(strings.ToLower(c.ID), search)
		}
		return true
	})

	Render(w, r, http.StatusOK, views.CaseSwitcher(env, cases, from, to), nil)
}

func (h *Handler) CaseSummary(w http.ResponseWriter, r *http.Request) {
	cid := r.PathValue("cid")
	obj, err := h.Store.GetCaseWithAssignees(cid)
	if errors.Is(err, model.ErrNotFound) {
		NotFound(w, r, err)
		return
	} else if err != nil {
		Err(w, r, err)
		return
	}

	assets, err := h.Store.ListAssets(cid)
	if err != nil {
		Err(w, r, err)
		return
	}

	indicators, err := h.Store.ListIndicatorsLean(cid)
	if err != nil {
		Err(w, r, err)
		return
	}

	keyEvents, err := h.Store.ListFlaggedEvents(cid)
	if err != nil {
		Err(w, r, err)
		return
	}

	Render(w, r, http.StatusOK, views.CasesSummary(h.Env(r), obj, keyEvents, assets, indicators), nil)
}
