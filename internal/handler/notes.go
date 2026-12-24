package handler

import (
	"encoding/csv"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"time"

	"github.com/sprungknoedl/dagobert/internal/model"
	"github.com/sprungknoedl/dagobert/internal/views"
	"github.com/sprungknoedl/dagobert/pkg/fp"
	"github.com/sprungknoedl/dagobert/pkg/valid"
)

var noteCSV = views.CSVSpec{
	Columns: []string{"ID", "Title", "Category", "Description", "Custom"},
	Sample:  []string{"", "Sample Note", "General", "A fictional note created from the CSV import sample.", ""},
}

func (h *Handler) NoteList(w http.ResponseWriter, r *http.Request) {
	cid := r.PathValue("cid")
	list, err := h.Store.ListNotes(cid)
	if err != nil {
		Err(w, r, err)
		return
	}

	Render(w, r, http.StatusOK, views.NotesMany(h.Env(r), list), list)
}

func (h *Handler) NoteExport(w http.ResponseWriter, r *http.Request) {
	cid := r.PathValue("cid")
	list, err := h.Store.ListNotes(cid)
	if err != nil {
		Err(w, r, err)
		return
	}

	kase := GetCase(h.Store, r)
	filename := fmt.Sprintf("%s - %s - Notes.csv", time.Now().Format("20060102"), kase.Name)
	w.Header().Set("Content-Disposition", "attachment; filename=\""+filename+"\"")
	w.WriteHeader(http.StatusOK)

	cw := csv.NewWriter(w)
	cw.Write(noteCSV.Columns)
	for _, e := range list {
		cw.Write([]string{
			e.ID,
			e.Title,
			e.Category,
			e.Description,
			e.Custom.JSON(),
		})
	}

	cw.Flush()
	if err := cw.Error(); err != nil {
		slog.Error("failed to write note export csv", "err", err, "raddr", r.RemoteAddr, "case", cid)
	}
}

var unsafeFilenameChars = regexp.MustCompile(`[/\\:*?"<>|\x00-\x1f\x7f]`)

func (h *Handler) NoteDownload(w http.ResponseWriter, r *http.Request) {
	cid := r.PathValue("cid")
	obj, err := h.Store.GetNote(cid, r.PathValue("id"))
	if errors.Is(err, model.ErrNotFound) {
		NotFound(w, r, err)
		return
	} else if err != nil {
		Err(w, r, err)
		return
	}

	kase := GetCase(h.Store, r)
	filename := unsafeFilenameChars.ReplaceAllString(
		fmt.Sprintf("%s - %s - %s.md", time.Now().Format("20060102"), kase.Name, obj.Title), "_")
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprintf(w, "# %s\n\n%s", obj.Title, obj.Description)
}

func (h *Handler) NoteImport(w http.ResponseWriter, r *http.Request) {
	cid := r.PathValue("cid")
	uri := fmt.Sprintf("/cases/%s/notes/", cid)
	ImportCSV(h.Store, w, r, uri, noteCSV, func(tx *model.Store, rec []string) error {
		var custom model.Custom
		if err := custom.Scan(rec[4]); err != nil {
			return valid.ValidationError{"Custom": valid.Condition{Name: "Custom", Invalid: true, Message: err.Error()}}
		}

		obj := model.Note{
			ID:          fp.If(rec[0] == "", fp.Random(10), rec[0]),
			Title:       rec[1],
			Category:    rec[2],
			Description: rec[3],
			CaseID:      cid,
			Custom:      custom,
		}

		return tx.SaveNote(cid, obj)
	})
}

func (h *Handler) NoteEdit(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	cid := r.PathValue("cid")
	obj := model.Note{ID: id, CaseID: cid}
	if id != "new" {
		var err error
		obj, err = h.Store.GetNote(cid, id)
		if errors.Is(err, model.ErrNotFound) {
			NotFound(w, r, err)
			return
		} else if err != nil {
			Err(w, r, err)
			return
		}
	}

	Render(w, r, http.StatusOK, views.NotesOne(h.Env(r), obj, valid.ValidationError{}), obj)
}

func (h *Handler) NoteSave(w http.ResponseWriter, r *http.Request) {
	dto := model.Note{}
	if !LoadForPatch(w, r, &dto, h.Store.GetNote) {
		return
	}
	err := Decode(h.Store, r, &dto, ValidateNote)
	// the URL wins over IDs in the body, as the permission check only sees the URL
	dto.ID, dto.CaseID = r.PathValue("id"), r.PathValue("cid")
	if vr, ok := errors.AsType[valid.ValidationError](err); ok {
		Render(w, r, http.StatusUnprocessableEntity, views.NotesOne(h.Env(r), dto, vr), vr)
		return
	} else if err != nil {
		Warn(w, r, err)
		return
	}

	dto.Custom = CollectCustom(r, dto.Custom)

	new := dto.ID == "new"
	dto.ID = fp.If(new, fp.Random(10), dto.ID)
	if err := h.Store.SaveNote(dto.CaseID, dto); err != nil {
		Err(w, r, err)
		return
	}

	RedirectAfterSave(w, r, fmt.Sprintf("/cases/%s/notes/", dto.CaseID), dto)
}

func (h *Handler) NoteDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	cid := r.PathValue("cid")
	if r.URL.Query().Get("confirm") != "yes" && !wantsJSON(r) {
		uri := fmt.Sprintf("/cases/%s/notes/%s?confirm=yes", cid, id)
		Render(w, r, http.StatusOK, views.ConfirmDialog(uri), nil)
		return
	}

	err := h.Store.DeleteNote(cid, id)
	if err != nil {
		Err(w, r, err)
		return
	}

	if wantsJSON(r) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/cases/%s/notes/", cid), http.StatusSeeOther)
}
