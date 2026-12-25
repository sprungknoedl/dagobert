package model

import (
	"errors"
	"fmt"
	"slices"

	"github.com/sprungknoedl/dagobert/pkg/fp"
	"gorm.io/gorm"
)

type Case struct {
	ID             string
	Name           string
	Summary        string
	Classification string
	Severity       string
	Outcome        string
	Closed         bool
	IsTemplate     bool
	OpenedAt       Date
	ClosedAt       Date
	Custom         Custom `form:"-"`

	SketchID int

	Assets     []Asset     // `gorm:"->"`
	Events     []Event     // `gorm:"->"`
	Evidences  []Evidence  // `gorm:"->"`
	Indicators []Indicator // `gorm:"->"`
	Malware    []Malware   // `gorm:"->"`
	Notes      []Note      // `gorm:"->"`
	Tasks      []Task      // `gorm:"->"`

	// Investigation is only filled for report templates.
	Investigation []*ReportEntry `gorm:"-" json:"-" form:"-" expr:"-"`

	Assignees []User `gorm:"many2many:case_assignees;" expr:"-"`
}

func (c Case) String() string {
	if c.ID != "" {
		return fmt.Sprintf("#%s - %s", c.ID, c.Name)
	} else {
		return ""
	}
}

func (c Case) HasAssignee(uid string) bool {
	return slices.ContainsFunc(c.Assignees, func(u User) bool { return u.ID == uid })
}

func (store *Store) ListCases() ([]Case, error) {
	list := []Case{}
	tx := store.DB.
		Where("is_template = ?", false).
		Order("name asc").
		Find(&list)
	return list, tx.Error
}

func (store *Store) ListTemplates() ([]Case, error) {
	list := []Case{}
	tx := store.DB.
		Where("is_template = ?", true).
		Order("name asc").
		Find(&list)
	return list, tx.Error
}

func (store *Store) ListCasesWithAssignees() ([]Case, error) {
	list := []Case{}
	tx := store.DB.
		Preload("Assignees").
		Where("is_template = ?", false).
		Order("name asc, id asc").
		Find(&list)
	return list, tx.Error
}

// CloneCaseContents creates dst (which the caller has populated with a fresh ID,
// the IsTemplate flag, a name, and the three case-level defaults) and copies the
// source case's investigation entries, tasks and notes into it. Findings are
// never copied. Each cloned row gets a fresh ID and the destination CaseID;
// entries are reopened and tasks reset to not-done with a blank due date. It
// returns the saved destination case.
func (store *Store) CloneCaseContents(srcID string, dst Case) (Case, error) {
	// run every insert in one transaction so a failure half-way leaves no
	// partially-populated case behind
	err := store.Transaction(func(tx *Store) error {
		if err := tx.SaveCase(dst); err != nil {
			return err
		}

		entries, err := tx.ListInvestigation(srcID)
		if err != nil {
			return err
		}
		ids := map[string]string{}
		// page order lists parents before their children
		for _, e := range entries {
			ids[e.ID] = fp.Random(10)
			obj := InvestigationEntry{
				ID:       ids[e.ID],
				Number:   e.Number,
				Kind:     e.Kind,
				Title:    e.Title,
				Priority: e.Priority,
				Custom:   e.Custom,
			}
			if e.ParentID != nil {
				parent := ids[*e.ParentID]
				obj.ParentID = &parent
			}
			if err := tx.SaveInvestigationEntry(dst.ID, obj); err != nil {
				return err
			}
		}

		tasks, err := tx.ListTasks(srcID)
		if err != nil {
			return err
		}
		for _, t := range tasks {
			t.ID = fp.Random(10)
			t.CaseID = dst.ID
			t.Done = false
			t.DateDue = Time{}
			t.OwnerID = nil
			if err := tx.SaveTask(dst.ID, t); err != nil {
				return err
			}
		}

		notes, err := tx.ListNotes(srcID)
		if err != nil {
			return err
		}
		for _, n := range notes {
			n.ID = fp.Random(10)
			n.CaseID = dst.ID
			if err := tx.SaveNote(dst.ID, n); err != nil {
				return err
			}
		}

		return nil
	})
	if err != nil {
		return Case{}, err
	}

	return dst, nil
}

func (store *Store) GetCase(cid string) (Case, error) {
	// special case for "dumb" routes and "add" forms, where the {cid} path
	// value is empty or the "new" sentinel rather than a real case id
	if cid == "" || cid == "new" {
		return Case{}, nil
	}

	obj := Case{}
	tx := store.DB.First(&obj, "id = ?", cid)
	return obj, tx.Error
}

func (store *Store) GetCaseWithAssignees(cid string) (Case, error) {
	obj := Case{}
	tx := store.DB.Preload("Assignees").First(&obj, "id = ?", cid)
	return obj, tx.Error
}

func (store *Store) GetCaseFull(cid string) (Case, error) {
	obj := Case{}
	tx := store.DB.
		Preload("Assets").
		Preload("Events").
		Preload("Evidences").
		Preload("Indicators").
		Preload("Malware").
		Preload("Notes").
		Preload("Tasks").
		First(&obj, "id = ?", cid)
	return obj, tx.Error
}

func (store *Store) SaveCase(obj Case) error {
	return store.DB.Transaction(func(tx *gorm.DB) error {
		return errors.Join(
			tx.Omit("Assignees").Save(&obj).Error,
			tx.Model(&obj).Association("Assignees").Replace(obj.Assignees),
		)
	})
}

func (store *Store) DeleteCase(cid string) error {
	return store.Transaction(func(tx *Store) error {
		// these tables carry no foreign key, so the case FK cascade does not reach them
		for _, obj := range []any{&Comment{}, &Enrichment{}, &EvidenceLog{}} {
			if err := tx.DB.Delete(obj, "case_id = ?", cid).Error; err != nil {
				return err
			}
		}
		return tx.DB.Delete(Case{}, "id = ?", cid).Error
	})
}
