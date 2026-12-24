package model

import "gorm.io/gorm/clause"

type Task struct {
	ID      string
	Type    string
	Task    string
	Done    bool
	Timer   bool
	DateDue Time
	CaseID  string
	Custom  Custom `form:"-"`

	OwnerID *string
	Owner   User
}

func (store *Store) ListTasks(cid string) ([]Task, error) {
	list := []Task{}
	tx := store.DB.
		Preload("Owner").
		Where("case_id = ?", cid).
		Order("date_due asc, id asc").
		Find(&list)
	return list, tx.Error
}

func (store *Store) GetTask(cid string, id string) (Task, error) {
	obj := Task{}
	tx := store.DB.Preload("Owner").First(&obj, "id = ? AND case_id = ?", id, cid)
	return obj, tx.Error
}

func (store *Store) SaveTask(cid string, obj Task) error {
	obj.CaseID = cid
	if err := store.assertCaseOwnership(&Task{}, obj.ID, cid); err != nil {
		return err
	}
	return store.DB.Omit(clause.Associations).Save(&obj).Error
}

func (store *Store) DeleteTask(cid string, id string) error {
	return store.Transaction(func(tx *Store) error {
		if err := tx.deleteObjectComments(cid, "tasks", id); err != nil {
			return err
		}
		return tx.DB.Delete(&Task{}, "id = ? AND case_id = ?", id, cid).Error
	})
}
