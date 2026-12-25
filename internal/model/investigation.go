package model

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"gorm.io/gorm/clause"
)

// The stances of a linked record are fixed, as the for/against counts depend on them.
const (
	StanceSupports    = "supports"
	StanceContradicts = "contradicts"
	StanceContext     = "context"
)

// InvestigationEntry is a question, hypothesis or lead of a case. An empty
// Outcome means the entry is open.
type InvestigationEntry struct {
	ID         string
	CaseID     string
	Number     int // assigned on create, unique in the case
	ParentID   *string
	Kind       string
	Title      string
	Priority   string
	OwnerID    *string
	Owner      User
	Answer     string
	Confidence string
	Outcome    string
	Custom     Custom `form:"-"`

	// linked records by stance, as "<kind>/<id>" refs
	Supports    []string `gorm:"-"`
	Contradicts []string `gorm:"-"`
	Context     []string `gorm:"-"`
}

func (InvestigationEntry) TableName() string { return "investigation" }

// Handle is the short name of an entry, like "Q-001". The number alone is
// unique, so custom kinds may share a first letter.
func (e InvestigationEntry) Handle() string {
	prefix := ""
	if kind := []rune(e.Kind); len(kind) > 0 {
		prefix = strings.ToUpper(string(kind[:1])) + "-"
	}
	return fmt.Sprintf("%s%03d", prefix, e.Number)
}

type InvestigationLink struct {
	EntryID  string `gorm:"primaryKey"`
	Kind     string `gorm:"primaryKey"`
	ObjectID string `gorm:"primaryKey"`
	Stance   string
}

func (e InvestigationEntry) links() []InvestigationLink {
	links := []InvestigationLink{}
	for stance, refs := range map[string][]string{StanceSupports: e.Supports, StanceContradicts: e.Contradicts, StanceContext: e.Context} {
		for _, ref := range refs {
			kind, id, _ := strings.Cut(ref, "/")
			links = append(links, InvestigationLink{EntryID: e.ID, Kind: kind, ObjectID: id, Stance: stance})
		}
	}
	return links
}

func (e *InvestigationEntry) setLinks(links []InvestigationLink) {
	e.Supports, e.Contradicts, e.Context = []string{}, []string{}, []string{}
	for _, l := range links {
		ref := l.Kind + "/" + l.ObjectID
		switch l.Stance {
		case StanceSupports:
			e.Supports = append(e.Supports, ref)
		case StanceContradicts:
			e.Contradicts = append(e.Contradicts, ref)
		default:
			e.Context = append(e.Context, ref)
		}
	}
}

// ListInvestigation returns the entries of a case in page order: top-level
// entries, each followed by its children.
func (store *Store) ListInvestigation(cid string) ([]InvestigationEntry, error) {
	list := []InvestigationEntry{}
	if err := store.DB.Preload("Owner").Where("case_id = ?", cid).Find(&list).Error; err != nil {
		return nil, err
	}

	links := []InvestigationLink{}
	ids := store.DB.Model(&InvestigationEntry{}).Select("id").Where("case_id = ?", cid)
	if err := store.DB.Where("entry_id IN (?)", ids).Order("kind, object_id").Find(&links).Error; err != nil {
		return nil, err
	}
	byEntry := map[string][]InvestigationLink{}
	for _, l := range links {
		byEntry[l.EntryID] = append(byEntry[l.EntryID], l)
	}
	for i := range list {
		list[i].setLinks(byEntry[list[i].ID])
	}

	valueLists, err := store.ListValueLists()
	if err != nil {
		return nil, err
	}
	return sortInvestigation(list, valueLists.InvestigationPriorities), nil
}

// sortInvestigation orders siblings open first, then by priority in value-list
// order with no priority last.
func sortInvestigation(list []InvestigationEntry, priorities []ValueListItem) []InvestigationEntry {
	rank := func(priority string) int {
		i := slices.IndexFunc(priorities, func(v ValueListItem) bool { return v.Name == priority })
		if i < 0 {
			return len(priorities)
		}
		return i
	}
	closed := func(e InvestigationEntry) int {
		if e.Outcome == "" {
			return 0
		}
		return 1
	}
	slices.SortFunc(list, func(a, b InvestigationEntry) int {
		return cmp.Or(
			cmp.Compare(closed(a), closed(b)),
			cmp.Compare(rank(a.Priority), rank(b.Priority)),
			cmp.Compare(a.Title, b.Title),
			cmp.Compare(a.ID, b.ID),
		)
	})

	children := map[string][]InvestigationEntry{}
	for _, e := range list {
		if e.ParentID != nil {
			children[*e.ParentID] = append(children[*e.ParentID], e)
		}
	}
	sorted := make([]InvestigationEntry, 0, len(list))
	for _, e := range list {
		if e.ParentID == nil {
			sorted = append(append(sorted, e), children[e.ID]...)
		}
	}
	return sorted
}

func (store *Store) GetInvestigationEntry(cid string, id string) (InvestigationEntry, error) {
	obj := InvestigationEntry{}
	if err := store.DB.Preload("Owner").First(&obj, "id = ? AND case_id = ?", id, cid).Error; err != nil {
		return obj, err
	}
	links := []InvestigationLink{}
	err := store.DB.Where("entry_id = ?", id).Order("kind, object_id").Find(&links).Error
	obj.setLinks(links)
	return obj, err
}

// SaveInvestigationEntry saves the entry and replaces its links. The parent and
// the linked records must belong to the case.
func (store *Store) SaveInvestigationEntry(cid string, obj InvestigationEntry) error {
	obj.CaseID = cid
	if err := store.assertCaseOwnership(&InvestigationEntry{}, obj.ID, cid); err != nil {
		return err
	}
	return store.Transaction(func(tx *Store) error {
		if obj.ParentID != nil {
			if ok, err := tx.HasCaseObject(cid, "investigation", *obj.ParentID); err != nil {
				return err
			} else if !ok {
				return ErrForeignCase
			}
		}
		if err := tx.assignNumber(&obj); err != nil {
			return err
		}
		if err := tx.DB.Omit(clause.Associations).Save(&obj).Error; err != nil {
			return err
		}
		if err := tx.DB.Delete(&InvestigationLink{}, "entry_id = ?", obj.ID).Error; err != nil {
			return err
		}
		for _, link := range obj.links() {
			if err := tx.SaveInvestigationLink(cid, link); err != nil {
				return err
			}
		}
		return nil
	})
}

// assignNumber keeps the number of a stored entry. A new entry keeps the number
// it brings along from an archive or template if that is free in the case.
func (store *Store) assignNumber(obj *InvestigationEntry) error {
	list := []InvestigationEntry{}
	if err := store.DB.Select("id", "number").Where("case_id = ?", obj.CaseID).Find(&list).Error; err != nil {
		return err
	}
	last, taken := 0, false
	for _, e := range list {
		if e.ID == obj.ID {
			obj.Number = e.Number
			return nil
		}
		last = max(last, e.Number)
		taken = taken || e.Number == obj.Number
	}
	if taken || obj.Number <= 0 {
		obj.Number = last + 1
	}
	return nil
}

// SaveInvestigationLink links a record of the case to an entry of the case,
// replacing the stance of an existing link.
func (store *Store) SaveInvestigationLink(cid string, link InvestigationLink) error {
	for kind, id := range map[string]string{"investigation": link.EntryID, link.Kind: link.ObjectID} {
		if ok, err := store.HasCaseObject(cid, kind, id); err != nil {
			return err
		} else if !ok {
			return ErrForeignCase
		}
	}
	return store.DB.Clauses(clause.OnConflict{UpdateAll: true}).Create(&link).Error
}

// DeleteInvestigationEntry removes an entry. The foreign keys remove its links
// and clear the reference of its children.
func (store *Store) DeleteInvestigationEntry(cid string, id string) error {
	return store.Transaction(func(tx *Store) error {
		if err := tx.deleteObjectRefs(cid, "investigation", id); err != nil {
			return err
		}
		return tx.DB.Delete(&InvestigationEntry{}, "id = ? AND case_id = ?", id, cid).Error
	})
}

// LinkedRecords are records of a case that entries can link to.
type LinkedRecords struct {
	Events     []Event
	Assets     []Asset
	Indicators []Indicator
	Malware    []Malware
	Evidences  []Evidence
}

func (store *Store) ListLinkedRecords(cid string) (r LinkedRecords, err error) {
	if r.Events, err = store.ListEvents(cid); err != nil {
		return r, err
	}
	if r.Assets, err = store.ListAssets(cid); err != nil {
		return r, err
	}
	if r.Indicators, err = store.ListIndicatorsLean(cid); err != nil {
		return r, err
	}
	if r.Malware, err = store.ListMalware(cid); err != nil {
		return r, err
	}
	r.Evidences, err = store.ListEvidences(cid)
	return r, err
}

// Select returns the records named by refs.
func (r LinkedRecords) Select(refs []string) LinkedRecords {
	want := map[string]bool{}
	for _, ref := range refs {
		want[ref] = true
	}
	return LinkedRecords{
		Events:     selectRefs(r.Events, want, func(x Event) string { return "events/" + x.ID }),
		Assets:     selectRefs(r.Assets, want, func(x Asset) string { return "assets/" + x.ID }),
		Indicators: selectRefs(r.Indicators, want, func(x Indicator) string { return "indicators/" + x.ID }),
		Malware:    selectRefs(r.Malware, want, func(x Malware) string { return "malware/" + x.ID }),
		Evidences:  selectRefs(r.Evidences, want, func(x Evidence) string { return "evidences/" + x.ID }),
	}
}

func selectRefs[T any](list []T, want map[string]bool, ref func(T) string) []T {
	out := []T{}
	for _, x := range list {
		if want[ref(x)] {
			out = append(out, x)
		}
	}
	return out
}

// ReportEntry is the view of an entry that report templates get: relations are
// resolved and the linked records replace their refs.
type ReportEntry struct {
	InvestigationEntry
	Parent      *ReportEntry
	Children    []*ReportEntry
	Supports    LinkedRecords
	Contradicts LinkedRecords
	Context     LinkedRecords
}
