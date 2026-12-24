package handler

import (
	"errors"
	"fmt"
	"net/http"
	"slices"

	"github.com/sprungknoedl/dagobert/internal/model"
	"github.com/sprungknoedl/dagobert/internal/views"
	"github.com/sprungknoedl/dagobert/pkg/valid"
)

func (h *Handler) APIKeyList(w http.ResponseWriter, r *http.Request) {
	list, err := h.Store.ListAPIKeys()
	if err != nil {
		Err(w, r, err)
		return
	}

	Render(w, r, http.StatusOK, views.SettingsAPIKeysMany(h.Env(r), list), nil)
}

func (h *Handler) APIKeyEdit(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	obj := model.APIKey{Key: key}
	if key != "new" {
		var err error
		obj, err = h.Store.GetAPIKey(key)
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

	Render(w, r, http.StatusOK, views.SettingsAPIKeysOne(h.Env(r), obj, users, valid.ValidationError{}), nil)
}

func (h *Handler) APIKeySave(w http.ResponseWriter, r *http.Request) {
	dto := model.APIKey{}
	decodeErr := Decode(h.Store, r, &dto, ValidateAPIKey)
	dto.Key = r.PathValue("key") // the URL wins over the body

	users, err := assignableUsers(h.Store)
	if err != nil {
		Err(w, r, err)
		return
	}

	// an existing key keeps its hash, hint and user
	obj := model.APIKey{Key: dto.Key}
	if dto.Key != "new" {
		obj, err = h.Store.GetAPIKey(dto.Key)
		if errors.Is(err, model.ErrNotFound) {
			NotFound(w, r, err)
			return
		} else if err != nil {
			Err(w, r, err)
			return
		}
	}

	var keyErr error
	switch {
	case dto.Key != "new":
		if (obj.Type == model.APIKeyTypeMCP) != (dto.Type == model.APIKeyTypeMCP) {
			keyErr = valid.ValidationError{"Type": valid.Condition{Name: "Type", Invalid: true,
				Message: "A key cannot be changed to or from the MCP type."}}
		}
	case dto.Type == model.APIKeyTypeMCP:
		if dto.UserID == nil || !slices.ContainsFunc(users, func(u model.User) bool { return u.ID == *dto.UserID }) {
			keyErr = valid.ValidationError{"UserID": valid.Condition{Name: "UserID", Invalid: true,
				Message: "An MCP key needs a user."}}
		}
		obj.UserID = dto.UserID
	}

	if err := JoinV(decodeErr, keyErr); err != nil {
		if vr, ok := errors.AsType[valid.ValidationError](err); ok {
			dto.UserID = obj.UserID
			Render(w, r, http.StatusUnprocessableEntity, views.SettingsAPIKeysOne(h.Env(r), dto, users, vr), nil)
			return
		}
		Warn(w, r, err)
		return
	}
	obj.Type = dto.Type
	obj.Name = dto.Name

	if dto.Key == "new" {
		h.issueAPIKey(w, r, obj, "/settings/api-keys/")
		return
	}

	if err := h.Store.SaveAPIKey(obj); err != nil {
		Err(w, r, err)
		return
	}

	RedirectAfterSave(w, r, "/settings/api-keys/", nil)
}

// issueAPIKey mints a key for obj and reveals the plaintext.
func (h *Handler) issueAPIKey(w http.ResponseWriter, r *http.Request, obj model.APIKey, back string) {
	plaintext, hash, hint := model.GenerateAPIKey()
	obj.Key, obj.Hint = hash, hint
	if err := h.Store.SaveAPIKey(obj); err != nil {
		Err(w, r, err)
		return
	}

	// reveal the plaintext exactly once; it lives only in this response
	Render(w, r, http.StatusOK, views.SettingsAPIKeysReveal(h.Env(r), plaintext, back), nil)
}

func (h *Handler) APIKeyDelete(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	if r.URL.Query().Get("confirm") != "yes" {
		uri := fmt.Sprintf("/settings/api-keys/%s?confirm=yes", key)
		Render(w, r, http.StatusOK, views.ConfirmDialog(uri), nil)
		return
	}

	if err := h.Store.DeleteAPIKey(key); err != nil {
		Err(w, r, err)
		return
	}

	http.Redirect(w, r, "/settings/api-keys/", http.StatusSeeOther)
}

// ownKeys loads the MCP keys of the signed-in user. It answers the request and
// returns false for built-in principals, which have no keys of their own.
func (h *Handler) ownKeys(w http.ResponseWriter, r *http.Request) (model.User, []model.APIKey, bool) {
	user := GetUser(r)
	if user.Builtin() {
		Forbidden(w, r)
		return user, nil, false
	}

	keys, err := h.Store.ListUserAPIKeys(user.ID)
	if err != nil {
		Err(w, r, err)
		return user, nil, false
	}
	return user, keys, true
}

// ownKey returns the key addressed by r if it is one of keys, so users can not
// see or change the keys of others.
func ownKey(w http.ResponseWriter, r *http.Request, keys []model.APIKey, key string) (model.APIKey, bool) {
	i := slices.IndexFunc(keys, func(k model.APIKey) bool { return k.Key == key })
	if i < 0 {
		NotFound(w, r, model.ErrNotFound)
		return model.APIKey{}, false
	}
	return keys[i], true
}

func (h *Handler) OwnKeyList(w http.ResponseWriter, r *http.Request) {
	_, keys, ok := h.ownKeys(w, r)
	if !ok {
		return
	}

	// ?edit= turns the form into a rename of an existing key
	edit := model.APIKey{Key: "new"}
	if key := r.URL.Query().Get("edit"); key != "" {
		if edit, ok = ownKey(w, r, keys, key); !ok {
			return
		}
	}

	Render(w, r, http.StatusOK, views.OwnKeysDialog(h.Env(r), keys, edit, valid.ValidationError{}), nil)
}

func (h *Handler) OwnKeySave(w http.ResponseWriter, r *http.Request) {
	user, keys, ok := h.ownKeys(w, r)
	if !ok {
		return
	}

	// only the name is taken from the request, type and user are fixed
	obj := model.APIKey{Key: r.PathValue("key"), Type: model.APIKeyTypeMCP, UserID: &user.ID}
	if obj.Key != "new" {
		if obj, ok = ownKey(w, r, keys, obj.Key); !ok {
			return
		}
	}
	obj.Name = r.FormValue("Name")

	if obj.Name == "" {
		vr := valid.ValidationError{"Name": valid.Condition{Name: "Name", Missing: true}}
		Render(w, r, http.StatusUnprocessableEntity, views.OwnKeysDialog(h.Env(r), keys, obj, vr), nil)
		return
	}

	if obj.Key == "new" {
		h.issueAPIKey(w, r, obj, "/auth/apikeys/")
		return
	}

	if err := h.Store.SaveAPIKey(obj); err != nil {
		Err(w, r, err)
		return
	}

	// no toast, which would close the drawer
	http.Redirect(w, r, "/auth/apikeys/", http.StatusSeeOther)
}

func (h *Handler) OwnKeyDelete(w http.ResponseWriter, r *http.Request) {
	_, keys, ok := h.ownKeys(w, r)
	if !ok {
		return
	}
	obj, ok := ownKey(w, r, keys, r.PathValue("key"))
	if !ok {
		return
	}

	if r.URL.Query().Get("confirm") != "yes" {
		uri := fmt.Sprintf("/auth/apikeys/%s?confirm=yes", obj.Key)
		Render(w, r, http.StatusOK, views.ConfirmDialog(uri, views.CommitInParent()), nil)
		return
	}

	if err := h.Store.DeleteAPIKey(obj.Key); err != nil {
		Err(w, r, err)
		return
	}

	http.Redirect(w, r, "/auth/apikeys/", http.StatusSeeOther)
}
