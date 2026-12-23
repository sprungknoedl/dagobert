package auth

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"strings"

	"github.com/casbin/casbin/v2"
	cm "github.com/casbin/casbin/v2/model"
	"github.com/sprungknoedl/dagobert/internal/model"
	"github.com/sprungknoedl/dagobert/pkg/fp"
)

type ACL struct {
	db       *model.Store
	enforcer *casbin.SyncedEnforcer
}

func newModel() cm.Model {
	m := cm.NewModel()
	m.AddDef("r", "r", "sub, obj, act")
	m.AddDef("p", "p", "sub, obj, act")
	m.AddDef("g", "g", "_, _")
	m.AddDef("e", "e", "some(where (p.eft == allow))")
	m.AddDef("m", "m", `(g(r.sub, p.sub) || p.sub == "*") && keyMatch(r.obj, p.obj) && (r.act == p.act || p.act == "*")`)
	return m
}

func NewACL(db *model.Store) *ACL {
	enforcer, err := casbin.NewSyncedEnforcer(newModel(), db)
	if err != nil {
		slog.Error("failed to init casbin enforcer", "err", err)
		os.Exit(1)
	}

	enforcer.EnableAutoSave(true)
	return &ACL{db, enforcer}
}

// UserEnforcer copies the rules of uid, its roles and the public subject into
// a request-scoped enforcer. Enforce scans every rule it holds, and list views
// check every row, so the full enforcer would scan all users' grants per row.
func (acl *ACL) UserEnforcer(uid string) (func(method, url string) (bool, error), error) {
	roles, err := acl.enforcer.GetImplicitRolesForUser(uid)
	if err != nil {
		return nil, err
	}
	e, err := casbin.NewEnforcer(newModel())
	if err != nil {
		return nil, err
	}
	for _, sub := range append([]string{uid, "*"}, roles...) {
		p, errP := acl.enforcer.GetFilteredPolicy(0, sub)
		g, errG := acl.enforcer.GetFilteredGroupingPolicy(0, sub)
		_, errAddP := e.AddPolicies(p)
		_, errAddG := e.AddGroupingPolicies(g)
		if err := errors.Join(errP, errG, errAddP, errAddG); err != nil {
			return nil, err
		}
	}
	return func(method, url string) (bool, error) {
		return e.Enforce(uid, url, method)
	}, nil
}

func (acl *ACL) Protect(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		uid := ""
		if usr, err := CurrentUser(r); err == nil {
			uid = usr.ID
		}

		// rules match the decoded path but the router splits the encoded one, so
		// /cases/A%2F..%2FB/ would pass as case A and reach handlers as "A/../B"
		encodedSlash := strings.Contains(strings.ToLower(r.URL.EscapedPath()), "%2f")
		if encodedSlash || !acl.Allowed(uid, r.URL.Path, r.Method) {
			slog.Warn(http.StatusText(http.StatusForbidden),
				"raddr", r.RemoteAddr,
				"uid", uid,
				"method", r.Method,
				"url", r.URL)
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(http.StatusText(http.StatusForbidden))) //nolint:errcheck // status already sent; nothing left to do on a body write failure
			return
		}

		next.ServeHTTP(w, r)
	})
}

// Enforce decides whether a "subject" can access a "object" with the operation "action", input parameters are usually: (sub, obj, act).
func (acl *ACL) Enforce(rvals ...any) (bool, error) {
	return acl.enforcer.Enforce(rvals...)
}

// SyncRole reloads all policies when the in-memory role of uid differs from
// role, which happens after another process such as `dagobert create-user`
// wrote to the database.
func (acl *ACL) SyncRole(uid string, role string) error {
	got, err := acl.enforcer.GetRolesForUser(uid)
	if err != nil {
		return err
	}
	if slices.Equal(got, fp.If(role == "", nil, []string{"role::" + role})) {
		return nil
	}
	return acl.enforcer.LoadPolicy()
}

func (acl *ACL) Allowed(uid string, url string, method string) bool {
	ok, _ := acl.Enforce(uid, url, method)
	return ok
}

func (acl *ACL) DeleteUser(uid string) error {
	if _, err := acl.enforcer.DeleteRolesForUser(uid); err != nil {
		return err
	}
	if _, err := acl.enforcer.DeletePermissionForUser(uid); err != nil {
		return err
	}
	if _, err := acl.enforcer.DeleteUser(uid); err != nil {
		return err
	}

	return nil
}

func (acl *ACL) SaveUserRole(uid string, role string) error {
	_, err := acl.enforcer.DeleteRolesForUser(uid)
	if err != nil {
		return err
	}

	_, err = acl.enforcer.AddRoleForUser(uid, "role::"+role)
	if err != nil {
		return err
	}

	return nil
}

func (acl *ACL) SaveUserPermissions(uid string, role string, cases []string) error {
	_, err := acl.enforcer.DeletePermissionsForUser(uid)
	if err != nil {
		return err
	}

	for _, c := range cases {
		obj := fmt.Sprintf("/cases/%s/*", c)
		act := fp.If(role == "Read-Only", http.MethodGet, "*")
		_, err := acl.enforcer.AddPermissionForUser(uid, obj, act)
		if err != nil {
			return err
		}
	}

	return nil
}

func (acl *ACL) SaveCasePermissions(cid string, users []string) error {
	obj := fmt.Sprintf("/cases/%s/*", cid)
	if err := acl.db.RemoveFilteredPolicy("p", "p", 1, obj); err != nil {
		return err
	}

	for _, uid := range users {
		user, err := acl.db.GetUser(uid)
		if err != nil {
			return err
		}

		act := fp.If(user.Role == "Read-Only", http.MethodGet, "*")
		if err := acl.db.AddPolicy("p", "p", []string{user.ID, obj, act}); err != nil {
			return err
		}
	}

	if err := acl.enforcer.LoadPolicy(); err != nil {
		return err
	}

	return nil
}
