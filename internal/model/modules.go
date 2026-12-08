package model

import (
	"bytes"
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/a-h/templ"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type Module interface {
	Name() string
	Description() string
	Validate() (Module, error)
	Supports(any) bool
	Run(context.Context, *Store, *Job) error
	RenderSettings() templ.Component
}

// AssetUpdater is implemented by modules with pinned external vendor data (Sigma
// rules, mapping files, etc.) that `dagobert update` fetches.
type AssetUpdater interface {
	UpdateAssets(ctx context.Context) error
}

type Job struct {
	ID       string
	Name     string
	Status   string
	Error    string
	Results  map[string]string `gorm:"serializer:json"`
	Settings map[string]string `gorm:"serializer:json"`

	CaseID   string
	Case     Case
	ObjectID string
	Object   Object `gorm:"type:bytes"`
}

type AutomationRule struct {
	ID        string
	Trigger   string
	Name      string
	Module    string
	Condition string
	Enabled   bool
	URL       string
}

type envelope struct {
	Kind string
	Data []byte
}

type Object struct {
	Payload any
}

func (o *Object) Scan(src any) error {
	if src == nil {
		o.Payload = nil
		return nil
	}

	// GORM usually gives us []byte or string for BLOBs
	data, ok := src.([]byte)
	if !ok {
		return errors.New("gorm object: database did not return []byte")
	}

	return o.UnmarshalJSON(data)
}

func (o *Object) UnmarshalJSON(data []byte) error {
	if len(data) == 0 {
		return nil
	}

	// Step A: Decode the outer envelope
	var env envelope
	dec := json.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&env); err != nil {
		return err
	}

	// Step B: Switch on 'Kind' to create the correct concrete type
	// This avoids the "local interface" panic because we decode into concrete structs.
	dec = json.NewDecoder(bytes.NewReader(env.Data))

	switch env.Kind {
	case "":
		// no type given -> empty payload
	case "case":
		var dst Case
		if err := dec.Decode(&dst); err != nil {
			return err
		}
		o.Payload = dst
	case "evidence":
		var dst Evidence
		if err := dec.Decode(&dst); err != nil {
			return err
		}
		o.Payload = dst
	case "indicator":
		var dst Indicator
		if err := dec.Decode(&dst); err != nil {
			return err
		}
		o.Payload = dst
	case "malware":
		var dst Malware
		if err := dec.Decode(&dst); err != nil {
			return err
		}
		o.Payload = dst
	default:
		return fmt.Errorf("gorm object: unknown kind '%s'", env.Kind)
	}

	return nil
}

func (o Object) Value() (driver.Value, error) {
	return o.MarshalJSON()
}

func (o Object) MarshalJSON() ([]byte, error) {
	if o.Payload == nil {
		return json.Marshal(nil)
	}

	// Step A: Identify the type and encode the specific payload into bytes
	var kind string
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)

	switch v := o.Payload.(type) {
	case Case:
		kind = "case"
		if err := enc.Encode(v); err != nil {
			return nil, err
		}
	case Evidence:
		kind = "evidence"
		if err := enc.Encode(v); err != nil {
			return nil, err
		}
	case Indicator:
		kind = "indicator"
		if err := enc.Encode(v); err != nil {
			return nil, err
		}
	case Malware:
		kind = "malware"
		if err := enc.Encode(v); err != nil {
			return nil, err
		}
	default:
		return nil, errors.New("gorm object: unsupported type")
	}

	// Step B: Wrap it in the envelope
	env := envelope{
		Kind: kind,
		Data: buf.Bytes(),
	}

	// Step C: Encode the envelope itself into a byte slice for DB
	var val bytes.Buffer
	enc = json.NewEncoder(&val)
	if err := enc.Encode(env); err != nil {
		return nil, err
	}

	return val.Bytes(), nil
}

func (store *Store) GetJobs(eid string) ([]Job, error) {
	list := []Job{}
	tx := store.DB.
		Where("object_id = ?", eid).
		Preload("Case", nil).
		Find(&list)
	return list, tx.Error
}

func (store *Store) PushJob(obj Job) error {
	return store.DB.Save(&obj).Error
}

// PopJob atomically claims the oldest scheduled job for one of the given
// modules, flipping it Scheduled→Running and returning it in a single
// UPDATE ... RETURNING. The single statement is what prevents two pool workers
// from claiming the same job (see TestPopJob). A worker that loses the race
// gets gorm.ErrRecordNotFound, same as an idle poll.
//
// Because RETURNING yields only the jobs row's own columns, the returned Job
// has its scalar fields set (including CaseID) but its Case association is NOT
// preloaded — unlike GetJobs, which Preloads it. The runner
// populates job.Case from job.CaseID after popping, so modules can rely on it.
func (store *Store) PopJob(modules []string) (Job, error) {
	// the UPDATE takes SQLite's write lock even when it matches nothing, so
	// idle polls would queue behind every other writer. A read needs no lock
	// in WAL mode.
	//
	// "name IN ?" with a slice only works because GORM expands it into
	// (?,?,...) itself; database/sql and the sqlite driver can't bind a slice.
	var found int
	tx := store.DB.Model(Job{}).Select("1").Where("status = ? AND name IN ?", "Scheduled", modules).Limit(1).Scan(&found)
	if tx.Error != nil {
		return Job{}, tx.Error
	}
	if tx.RowsAffected == 0 {
		return Job{}, gorm.ErrRecordNotFound
	}

	rowid := store.DB.Model(Job{}).Select("min(rowid)").Where("status = ? AND name IN ?", "Scheduled", modules)

	obj := Job{}
	err := store.DB.Model(&obj).
		Clauses(clause.Returning{}).
		Where("rowid = (?)", rowid).
		Updates(map[string]any{"status": "Running"}).
		Error
	if err != nil {
		return Job{}, err
	}
	if obj.ID == "" {
		return Job{}, gorm.ErrRecordNotFound
	}

	return obj, err
}

func (store *Store) AckJob(job Job) error {
	results, err := json.Marshal(job.Results)
	if err != nil {
		return err
	}

	return store.DB.Model(job).
		Where("id = ?", job.ID).
		Updates(map[string]any{"status": job.Status, "error": job.Error, "results": string(results)}).
		Error
}

func (store *Store) RescheduleStaleJobs() error {
	return store.DB.Model(&Job{}).
		Where("status = ?", "Running").
		Update("status", "Scheduled").
		Error
}

func (store *Store) ListAutomationRules() ([]AutomationRule, error) {
	list := []AutomationRule{}
	tx := store.DB.Find(&list)
	return list, tx.Error
}

func (store *Store) GetHook(id string) (AutomationRule, error) {
	obj := AutomationRule{}
	tx := store.DB.First(&obj, "id = ?", id)
	return obj, tx.Error
}

func (store *Store) SaveHook(obj AutomationRule) error {
	return store.DB.Save(&obj).Error
}

func (store *Store) DeleteHook(id string) error {
	return store.DB.Delete(AutomationRule{}, "id = ?", id).Error
}
