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

// EventAsset and EventIndicator are rows of the many2many link tables, used
// by ListEvents to join the linked records without Preload.
type EventAsset struct {
	EventID string
	AssetID string
	Asset   Asset
}

type EventIndicator struct {
	EventID     string
	IndicatorID string
	Indicator   Indicator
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

// ListEvents loads the links with one join query per association instead of
// Preload, which binds every event id and fails above SQLite's 32766 variable
// limit.
func (store *Store) ListEvents(cid string) ([]Event, error) {
	list := []Event{}
	if err := store.DB.Where("case_id = ?", cid).Order("time asc, id asc").Find(&list).Error; err != nil {
		return nil, err
	}

	ids := store.DB.Model(&Event{}).Select("id").Where("case_id = ?", cid)
	// the computed read-only fields are no columns of the joined tables and are thus omitted
	assets := []EventAsset{}
	if err := store.DB.Joins("Asset", store.DB.Omit("FirstSeen", "LastSeen", "Events")).
		Where("event_id IN (?)", ids).
		Find(&assets).Error; err != nil {
		return nil, err
	}
	indicators := []EventIndicator{}
	if err := store.DB.Joins("Indicator", store.DB.Omit("FirstSeen", "LastSeen", "Events", "OtherCases")).
		Where("event_id IN (?)", ids).
		Find(&indicators).Error; err != nil {
		return nil, err
	}

	pos := make(map[string]int, len(list))
	for i, ev := range list {
		pos[ev.ID] = i
	}
	for _, l := range assets {
		list[pos[l.EventID]].Assets = append(list[pos[l.EventID]].Assets, l.Asset)
	}
	for _, l := range indicators {
		list[pos[l.EventID]].Indicators = append(list[pos[l.EventID]].Indicators, l.Indicator)
	}
	return list, nil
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
