package handler

import (
	"cmp"
	"encoding/csv"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/sprungknoedl/dagobert/internal/model"
	"github.com/sprungknoedl/dagobert/internal/views"
	"github.com/sprungknoedl/dagobert/pkg/fp"
	"github.com/sprungknoedl/dagobert/pkg/valid"
)

var investigationCSV = views.CSVSpec{
	Columns: []string{"ID", "Parent ID", "Kind", "Title", "Priority", "Owner", "Answer", "Confidence", "Outcome", "Custom"},
	Sample:  []string{"", "", "Question", "A fictional question created from the CSV import sample.", "High", "", "", "", "", ""},
}

func invalidField(name, message string) error {
	return valid.ValidationError{name: valid.Condition{Name: name, Invalid: true, Message: message}}
}

// resolveParent enforces one level of nesting within a case. entries are all
// entries of the case, id is the entry being saved, an empty parent means none.
func resolveParent(entries []model.InvestigationEntry, id string, parent *string) (*string, error) {
	if parent == nil || *parent == "" {
		return nil, nil
	}
	i := slices.IndexFunc(entries, func(e model.InvestigationEntry) bool { return e.ID == *parent })
	switch {
	case *parent == id:
		return parent, invalidField("ParentID", "An entry can't be its own parent.")
	case i < 0:
		return parent, invalidField("ParentID", "Parent does not exist.")
	case entries[i].ParentID != nil:
		return parent, invalidField("ParentID", "Parent is already nested under another entry.")
	case slices.ContainsFunc(entries, func(e model.InvestigationEntry) bool { return e.ParentID != nil && *e.ParentID == id }):
		return parent, invalidField("ParentID", "An entry with children can't have a parent.")
	}
	return parent, nil
}

// checkLinks deduplicates the link lists of dto and rejects records of other
// cases and records with two stances.
func checkLinks(store *model.Store, cid string, dto *model.InvestigationEntry) error {
	seen := map[string]bool{}
	for _, list := range []struct {
		name string
		refs *[]string
	}{{"Supports", &dto.Supports}, {"Contradicts", &dto.Contradicts}, {"Context", &dto.Context}} {
		slices.Sort(*list.refs)
		*list.refs = append([]string{}, slices.Compact(*list.refs)...)
		for _, ref := range *list.refs {
			if seen[ref] {
				return invalidField(list.name, "A record can only have one stance.")
			}
			seen[ref] = true

			if ok, err := hasRecord(store, cid, ref); err != nil {
				return err
			} else if !ok {
				return invalidField(list.name, "Invalid record.")
			}
		}
	}
	return nil
}

// hasRecord reports whether ref names a linkable record of the case.
func hasRecord(store *model.Store, cid, ref string) (bool, error) {
	kind, id, _ := strings.Cut(ref, "/")
	if kind == "tasks" || kind == "investigation" {
		return false, nil
	}
	return store.HasCaseObject(cid, kind, id)
}

func (h *Handler) InvestigationList(w http.ResponseWriter, r *http.Request) {
	cid := r.PathValue("cid")
	list, err := h.Store.ListInvestigation(cid)
	if err != nil {
		Err(w, r, err)
		return
	}

	comments, err := h.Store.CountComments(cid)
	if err != nil {
		Err(w, r, err)
		return
	}

	Render(w, r, http.StatusOK, views.InvestigationMany(h.Env(r), list, comments), list)
}

func (h *Handler) InvestigationExport(w http.ResponseWriter, r *http.Request) {
	cid := r.PathValue("cid")
	list, err := h.Store.ListInvestigation(cid)
	if err != nil {
		Err(w, r, err)
		return
	}

	kase := GetCase(h.Store, r)
	filename := fmt.Sprintf("%s - %s - Investigation.csv", time.Now().Format("20060102"), kase.Name)
	w.Header().Set("Content-Disposition", "attachment; filename=\""+filename+"\"")
	w.WriteHeader(http.StatusOK)

	cw := csv.NewWriter(w)
	cw.Write(investigationCSV.Columns)
	for _, e := range list {
		parent := ""
		if e.ParentID != nil {
			parent = *e.ParentID
		}
		cw.Write([]string{
			e.ID,
			parent,
			e.Kind,
			e.Title,
			e.Priority,
			e.Owner.Login,
			e.Answer,
			e.Confidence,
			e.Outcome,
			e.Custom.JSON(),
		})
	}

	cw.Flush()
	if err := cw.Error(); err != nil {
		slog.Error("failed to write investigation export csv", "err", err, "raddr", r.RemoteAddr, "case", cid)
	}
}

func (h *Handler) InvestigationImport(w http.ResponseWriter, r *http.Request) {
	cid := r.PathValue("cid")
	uri := fmt.Sprintf("/cases/%s/investigation/", cid)

	// as for tasks, an unknown login leaves the entry unassigned
	users, err := assignableUsers(h.Store)
	if err != nil {
		Err(w, r, err)
		return
	}

	ImportCSV(h.Store, w, r, uri, investigationCSV, func(tx *model.Store, rec []string) error {
		var custom model.Custom
		if err := custom.Scan(rec[9]); err != nil {
			return invalidField("Custom", err.Error())
		}

		obj := model.InvestigationEntry{
			ID:         fp.If(rec[0] == "", fp.Random(10), rec[0]),
			CaseID:     cid,
			Kind:       rec[2],
			Title:      rec[3],
			Priority:   rec[4],
			Answer:     rec[6],
			Confidence: rec[7],
			Outcome:    rec[8],
			Custom:     custom,
		}
		for _, u := range users {
			if u.Login == rec[5] {
				obj.OwnerID = &u.ID
				break
			}
		}

		entries, err := tx.ListInvestigation(cid)
		if err != nil {
			return err
		}
		parentID, parentErr := resolveParent(entries, obj.ID, &rec[1])
		obj.ParentID = parentID

		// the CSV has no links, so a re-imported entry keeps them
		if i := slices.IndexFunc(entries, func(e model.InvestigationEntry) bool { return e.ID == obj.ID }); i >= 0 {
			obj.Supports, obj.Contradicts, obj.Context = entries[i].Supports, entries[i].Contradicts, entries[i].Context
		}

		valueLists, err := tx.ListValueLists()
		if err != nil {
			return err
		}
		var fieldErr error
		if vr := ValidateInvestigationEntry(&obj, valueLists); !vr.Valid() {
			fieldErr = vr
		}
		if err := JoinV(fieldErr, parentErr); err != nil {
			return err
		}

		return tx.SaveInvestigationEntry(cid, obj)
	})
}

// renderInvestigationForm loads the choices of the entry form and renders it.
func (h *Handler) renderInvestigationForm(w http.ResponseWriter, r *http.Request, status int, obj model.InvestigationEntry, vr valid.ValidationError, data any) {
	cid := r.PathValue("cid")
	users, err := assignableUsers(h.Store)
	if err != nil {
		Err(w, r, err)
		return
	}
	entries, err := h.Store.ListInvestigation(cid)
	if err != nil {
		Err(w, r, err)
		return
	}
	records, err := h.Store.ListLinkedRecords(cid)
	if err != nil {
		Err(w, r, err)
		return
	}
	Render(w, r, status, views.InvestigationOne(h.Env(r), obj, users, entries, records, vr), data)
}

func (h *Handler) InvestigationEdit(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	cid := r.PathValue("cid")
	obj := model.InvestigationEntry{ID: id, CaseID: cid}
	if id == "new" {
		valueLists, err := h.Store.ListValueLists()
		if err != nil {
			Err(w, r, err)
			return
		}
		if len(valueLists.InvestigationKinds) > 0 {
			obj.Kind = valueLists.InvestigationKinds[0].Name
		}
	} else {
		var err error
		obj, err = h.Store.GetInvestigationEntry(cid, id)
		if errors.Is(err, model.ErrNotFound) {
			NotFound(w, r, err)
			return
		} else if err != nil {
			Err(w, r, err)
			return
		}
	}

	h.renderInvestigationForm(w, r, http.StatusOK, obj, valid.ValidationError{}, obj)
}

func (h *Handler) InvestigationSave(w http.ResponseWriter, r *http.Request) {
	dto := model.InvestigationEntry{}
	if !LoadForPatch(w, r, &dto, h.Store.GetInvestigationEntry) {
		return
	}
	decodeErr := Decode(h.Store, r, &dto, ValidateInvestigationEntry)
	// the URL wins over IDs in the body, as the permission check only sees the URL
	dto.ID, dto.CaseID = r.PathValue("id"), r.PathValue("cid")

	users, err := assignableUsers(h.Store)
	if err != nil {
		Err(w, r, err)
		return
	}
	entries, err := h.Store.ListInvestigation(dto.CaseID)
	if err != nil {
		Err(w, r, err)
		return
	}
	// the number is never taken from the request
	dto.Number = 0
	if i := slices.IndexFunc(entries, func(e model.InvestigationEntry) bool { return e.ID == dto.ID }); i >= 0 {
		dto.Number = entries[i].Number
	}
	ownerID, ownerErr := resolveOwnerID(users, dto.OwnerID)
	parentID, parentErr := resolveParent(entries, dto.ID, dto.ParentID)
	linkErr := checkLinks(h.Store, dto.CaseID, &dto)

	if err := JoinV(decodeErr, ownerErr, parentErr, linkErr); err != nil {
		if vr, ok := errors.AsType[valid.ValidationError](err); ok {
			h.renderInvestigationForm(w, r, http.StatusUnprocessableEntity, dto, vr, vr)
			return
		}
		Warn(w, r, err)
		return
	}
	dto.OwnerID, dto.ParentID = ownerID, parentID
	dto.Custom = CollectCustom(r, dto.Custom)

	new := dto.ID == "new"
	dto.ID = fp.If(new, fp.Random(10), dto.ID)
	if err := h.Store.SaveInvestigationEntry(dto.CaseID, dto); err != nil {
		Err(w, r, err)
		return
	}
	// the response carries the assigned number and the current owner
	dto, err = h.Store.GetInvestigationEntry(dto.CaseID, dto.ID)
	if err != nil {
		Err(w, r, err)
		return
	}

	RedirectAfterSave(w, r, fmt.Sprintf("/cases/%s/investigation/", dto.CaseID), dto)
}

func (h *Handler) InvestigationDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	cid := r.PathValue("cid")
	if r.URL.Query().Get("confirm") != "yes" && !wantsJSON(r) {
		uri := fmt.Sprintf("/cases/%s/investigation/%s?confirm=yes", cid, id)
		Render(w, r, http.StatusOK, views.ConfirmDialog(uri), nil)
		return
	}

	err := h.Store.DeleteInvestigationEntry(cid, id)
	if err != nil {
		Err(w, r, err)
		return
	}

	if wantsJSON(r) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/cases/%s/investigation/", cid), http.StatusSeeOther)
}

// InvestigationAddForm links a record from its list page to an entry.
func (h *Handler) InvestigationAddForm(w http.ResponseWriter, r *http.Request) {
	entries, err := h.Store.ListInvestigation(r.PathValue("cid"))
	if err != nil {
		Err(w, r, err)
		return
	}

	obj := views.InvestigationAddRequest{Record: r.URL.Query().Get("record"), Stance: model.StanceContext}
	Render(w, r, http.StatusOK, views.InvestigationAdd(h.Env(r), obj, entries, valid.ValidationError{}), nil)
}

func (h *Handler) InvestigationAdd(w http.ResponseWriter, r *http.Request) {
	cid := r.PathValue("cid")
	dto := views.InvestigationAddRequest{}
	if err := Decode(h.Store, r, &dto, nil); err != nil {
		Warn(w, r, err)
		return
	}
	dto.Stance = cmp.Or(dto.Stance, model.StanceContext)

	entries, err := h.Store.ListInvestigation(cid)
	if err != nil {
		Err(w, r, err)
		return
	}
	valueLists, err := h.Store.ListValueLists()
	if err != nil {
		Err(w, r, err)
		return
	}
	found, err := hasRecord(h.Store, cid, dto.Record)
	if err != nil {
		Err(w, r, err)
		return
	}

	// the entry to create, unless an existing one is picked
	obj := model.InvestigationEntry{ID: fp.Random(10), CaseID: cid, Title: dto.Title}
	if len(valueLists.InvestigationKinds) > 0 {
		obj.Kind = valueLists.InvestigationKinds[0].Name
	}
	i := slices.IndexFunc(entries, func(e model.InvestigationEntry) bool { return e.ID == dto.EntryID && e.Outcome == "" })

	vr := valid.ValidationError{}
	invalid := func(name, message string) {
		vr[name] = valid.Condition{Name: name, Invalid: true, Message: message}
	}
	if !found {
		invalid("Record", "Invalid record.")
	}
	if !slices.Contains([]string{model.StanceSupports, model.StanceContradicts, model.StanceContext}, dto.Stance) {
		invalid("Stance", "Invalid stance.")
	}
	switch {
	case (dto.EntryID == "") == (dto.Title == ""):
		invalid("Title", "Pick an entry or type the title of a new one.")
	case dto.EntryID != "" && i < 0:
		invalid("EntryID", "Not an open entry of this case.")
	case dto.EntryID == "":
		if entryErr := ValidateInvestigationEntry(&obj, valueLists); !entryErr.Valid() {
			vr = entryErr
		}
	}
	if !vr.Valid() {
		Render(w, r, http.StatusUnprocessableEntity, views.InvestigationAdd(h.Env(r), dto, entries, vr), vr)
		return
	}

	err = h.Store.Transaction(func(tx *model.Store) error {
		if dto.EntryID == "" {
			if err := tx.SaveInvestigationEntry(cid, obj); err != nil {
				return err
			}
		} else {
			obj.ID = dto.EntryID
		}

		kind, id, _ := strings.Cut(dto.Record, "/")
		return tx.SaveInvestigationLink(cid, model.InvestigationLink{EntryID: obj.ID, Kind: kind, ObjectID: id, Stance: dto.Stance})
	})
	if err != nil {
		Err(w, r, err)
		return
	}

	saved, err := h.Store.GetInvestigationEntry(cid, obj.ID)
	if err != nil {
		Err(w, r, err)
		return
	}

	// the drawer opens over a record list, which stays as it is
	if mode := r.Header.Get("X-Up-Mode"); mode != "" && mode != "root" && !wantsJSON(r) {
		w.Header().Set("X-Up-Accept-Layer", `{"toast":"Added to investigation."}`)
		w.WriteHeader(http.StatusOK)
		return
	}
	RedirectAfterSave(w, r, fmt.Sprintf("/cases/%s/investigation/", cid), saved)
}
