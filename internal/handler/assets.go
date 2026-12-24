package handler

import (
	"encoding/csv"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/sprungknoedl/dagobert/internal/model"
	"github.com/sprungknoedl/dagobert/internal/views"
	"github.com/sprungknoedl/dagobert/pkg/fp"
	"github.com/sprungknoedl/dagobert/pkg/valid"
)

var assetCSV = views.CSVSpec{
	Columns: []string{"ID", "Status", "Type", "Name", "Addr", "Notes", "Custom"},
	Sample:  []string{"", "Under investigation", "Account", "WKS-01", "192.0.2.10", "A fictional asset created from the CSV import sample.", ""},
}

func (h *Handler) AssetList(w http.ResponseWriter, r *http.Request) {
	cid := r.PathValue("cid")
	list, err := h.Store.ListAssets(cid)
	if err != nil {
		Err(w, r, err)
		return
	}

	comments, err := h.Store.CountComments(cid)
	if err != nil {
		Err(w, r, err)
		return
	}

	Render(w, r, http.StatusOK, views.AssetsMany(h.Env(r), "Assets", list, comments), list)
}

func (h *Handler) AssetExport(w http.ResponseWriter, r *http.Request) {
	cid := r.PathValue("cid")
	list, err := h.Store.ListAssets(cid)
	if err != nil {
		Err(w, r, err)
		return
	}

	kase := GetCase(h.Store, r)
	filename := fmt.Sprintf("%s - %s - Assets.csv", time.Now().Format("20060102"), kase.Name)
	w.Header().Set("Content-Disposition", "attachment; filename=\""+filename+"\"")
	w.WriteHeader(http.StatusOK)

	cw := csv.NewWriter(w)
	cw.Write(assetCSV.Columns)
	for _, e := range list {
		cw.Write([]string{
			e.ID,
			e.Status,
			e.Type,
			e.Name,
			e.Addr,
			e.Notes,
			e.Custom.JSON(),
		})
	}

	cw.Flush()
	if err := cw.Error(); err != nil {
		slog.Error("failed to write asset export csv", "err", err, "raddr", r.RemoteAddr, "case", cid)
	}
}

func (h *Handler) AssetImport(w http.ResponseWriter, r *http.Request) {
	cid := r.PathValue("cid")
	uri := fmt.Sprintf("/cases/%s/assets/", cid)
	ImportCSV(h.Store, w, r, uri, assetCSV, func(tx *model.Store, rec []string) error {
		var custom model.Custom
		if err := custom.Scan(rec[6]); err != nil {
			return valid.ValidationError{"Custom": valid.Condition{Name: "Custom", Invalid: true, Message: err.Error()}}
		}

		obj := model.Asset{
			ID:     fp.If(rec[0] == "", fp.Random(10), rec[0]),
			CaseID: cid,
			Status: rec[1],
			Type:   rec[2],
			Name:   rec[3],
			Addr:   rec[4],
			Notes:  rec[5],
			Custom: custom,
		}

		return tx.SaveAsset(cid, obj)
	})
}

func (h *Handler) AssetEdit(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	cid := r.PathValue("cid")
	obj := model.Asset{ID: id, CaseID: cid}
	if id != "new" {
		var err error
		obj, err = h.Store.GetAsset(cid, id)
		if errors.Is(err, model.ErrNotFound) {
			NotFound(w, r, err)
			return
		} else if err != nil {
			Err(w, r, err)
			return
		}
	}

	Render(w, r, http.StatusOK, views.AssetsOne(h.Env(r), obj, valid.ValidationError{}), obj)
}

func (h *Handler) AssetSave(w http.ResponseWriter, r *http.Request) {
	dto := model.Asset{}
	if !LoadForPatch(w, r, &dto, h.Store.GetAsset) {
		return
	}
	err := Decode(h.Store, r, &dto, ValidateAsset)
	// the URL wins over IDs in the body, as the permission check only sees the URL
	dto.ID, dto.CaseID = r.PathValue("id"), r.PathValue("cid")
	if vr, ok := errors.AsType[valid.ValidationError](err); ok {
		Render(w, r, http.StatusUnprocessableEntity, views.AssetsOne(h.Env(r), dto, vr), vr)
		return
	} else if err != nil {
		Warn(w, r, err)
		return
	}

	other, err := h.Store.GetAssetByName(dto.CaseID, dto.Name)
	if err != nil && !errors.Is(err, model.ErrNotFound) {
		Err(w, r, err)
		return
	} else if err == nil && other.ID != dto.ID {
		vr := valid.ValidationError{"Name": valid.Condition{Name: "Name", Invalid: true,
			Message: "An asset with this name already exists in this case."}}
		Render(w, r, http.StatusUnprocessableEntity, views.AssetsOne(h.Env(r), dto, vr), vr)
		return
	}

	dto.Custom = CollectCustom(r, dto.Custom)

	new := dto.ID == "new"
	dto.ID = fp.If(new, fp.Random(10), dto.ID)
	if err := h.Store.SaveAsset(dto.CaseID, dto); err != nil {
		Err(w, r, err)
		return
	}

	RedirectAfterSave(w, r, fmt.Sprintf("/cases/%s/assets/", dto.CaseID), dto)
}

func (h *Handler) AssetDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	cid := r.PathValue("cid")
	if r.URL.Query().Get("confirm") != "yes" && !wantsJSON(r) {
		uri := fmt.Sprintf("/cases/%s/assets/%s?confirm=yes", cid, id)
		Render(w, r, http.StatusOK, views.ConfirmDialog(uri), nil)
		return
	}

	err := h.Store.DeleteAsset(cid, id)
	if err != nil {
		Err(w, r, err)
		return
	}

	if wantsJSON(r) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/cases/%s/assets/", cid), http.StatusSeeOther)
}
