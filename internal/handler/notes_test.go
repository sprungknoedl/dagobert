package handler

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/sprungknoedl/dagobert/internal/model"
)

func getNoteDownload(h *Handler, cid, id string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, "/cases/"+cid+"/notes/"+id+"/download", nil)
	r.SetPathValue("cid", cid)
	r.SetPathValue("id", id)
	rec := httptest.NewRecorder()
	h.NoteDownload(rec, r)
	return rec
}

func TestNoteDownload(t *testing.T) {
	db := setupArchiveDB(t)
	kase := seedCase(t, db)
	h := &Handler{Store: db}
	day := time.Now().Format("20060102")

	for _, n := range []model.Note{
		{ID: "n1", CaseID: kase.ID, Category: "General", Title: "Initial Access", Description: "Phishing **mail**"},
		{ID: "n2", CaseID: kase.ID, Category: "General", Title: "C2: 10.0.0.1/24", Description: "x"},
		{ID: "n3", CaseID: kase.ID, Category: "General", Title: "Empty"},
	} {
		if err := db.SaveNote(kase.ID, n); err != nil {
			t.Fatal(err)
		}
	}

	tests := []struct{ id, disposition, body string }{
		{"n1", `attachment; filename="` + day + ` - Operation Test - Initial Access.md"`, "# Initial Access\n\nPhishing **mail**"},
		{"n2", `attachment; filename="` + day + ` - Operation Test - C2_ 10.0.0.1_24.md"`, "# C2: 10.0.0.1/24\n\nx"},
		{"n3", `attachment; filename="` + day + ` - Operation Test - Empty.md"`, "# Empty\n\n"},
	}
	for _, tt := range tests {
		t.Run(tt.id, func(t *testing.T) {
			rec := getNoteDownload(h, kase.ID, tt.id)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", rec.Code)
			}
			if got := rec.Header().Get("Content-Type"); got != "text/markdown; charset=utf-8" {
				t.Errorf("Content-Type = %q", got)
			}
			if got := rec.Header().Get("Content-Disposition"); got != tt.disposition {
				t.Errorf("Content-Disposition = %q, want %q", got, tt.disposition)
			}
			if got := rec.Body.String(); got != tt.body {
				t.Errorf("body = %q, want %q", got, tt.body)
			}
		})
	}

	t.Run("other case", func(t *testing.T) {
		if rec := getNoteDownload(h, "other", "n1"); rec.Code != http.StatusNotFound {
			t.Errorf("status = %d, want 404", rec.Code)
		}
	})
}
