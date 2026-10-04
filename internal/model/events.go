package model

import (
	"errors"
	"slices"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type Event struct {
	ID         string `gorm:"primaryKey"`
	Time       Time
	Type       string
	Event      string
	Raw        string
	Source     string
	Flagged    bool
	CaseID     string
	Custom     Custom  `form:"-"`
	Techniques Strings `gorm:"type:text"`

	Assets     []Asset     `gorm:"many2many:event_assets;"`
	Indicators []Indicator `gorm:"many2many:event_indicators;"`
}

func (e Event) HasAsset(aid string) bool {
	return slices.ContainsFunc(e.Assets, func(x Asset) bool { return x.ID == aid })
}

func (e Event) HasIndicator(iid string) bool {
	return slices.ContainsFunc(e.Indicators, func(x Indicator) bool { return x.ID == iid })
}

func (e Event) HasTechnique(t string) bool {
	return slices.Contains(e.Techniques, t)
}

// ListEventTechniques returns events for cid with only the Techniques field
// populated, skipping the Assets/Indicators preloads ListEvents does. For
// read paths that only aggregate MITRE technique counts (dashboard, MITRE
// ATT&CK vis) and never touch the associations.
func (store *Store) ListEventTechniques(cid string) ([]Event, error) {
	list := []Event{}
	tx := store.DB.
		Select("techniques").
		Where("case_id = ?", cid).
		Find(&list)
	return list, tx.Error
}

func (store *Store) ListEvents(cid string) ([]Event, error) {
	list := []Event{}
	tx := store.DB.
		Preload("Assets").
		Preload("Indicators").
		Where("case_id = ?", cid).
		Order("time asc").
		Find(&list)
	return list, tx.Error
}

// ListFlaggedEvents returns the flagged events of a case without the
// Assets/Indicators preloads, for the case summary's key events.
func (store *Store) ListFlaggedEvents(cid string) ([]Event, error) {
	list := []Event{}
	tx := store.DB.
		Where("case_id = ? AND flagged", cid).
		Order("time asc").
		Find(&list)
	return list, tx.Error
}

func (store *Store) GetEvent(cid string, id string) (Event, error) {
	obj := Event{}
	tx := store.DB.
		Preload("Assets").
		Preload("Indicators").
		First(&obj, "id = ? AND case_id = ?", id, cid)
	return obj, tx.Error
}

func (store *Store) SaveEvent(cid string, obj Event, override bool) error {
	obj.CaseID = cid
	if err := store.assertCaseOwnership(&Event{}, obj.ID, cid); err != nil {
		return err
	}
	return store.DB.Transaction(func(tx *gorm.DB) error {
		res := tx.
			Clauses(clause.OnConflict{DoNothing: !override, UpdateAll: override}).
			Omit("Assets").
			Omit("Indicators").
			Create(&obj)
		if res.Error != nil || res.RowsAffected == 0 {
			// the event already existed and is kept as is, including its links
			return res.Error
		}
		return errors.Join(
			tx.Model(&obj).Association("Assets").Replace(obj.Assets),
			tx.Model(&obj).Association("Indicators").Replace(obj.Indicators),
		)
	})
}

func (store *Store) DeleteEvent(cid string, id string) error {
	return store.Transaction(func(tx *Store) error {
		if err := tx.deleteObjectComments(cid, "events", id); err != nil {
			return err
		}
		return tx.DB.Delete(&Event{}, "id = ? AND case_id = ?", id, cid).Error
	})
}
