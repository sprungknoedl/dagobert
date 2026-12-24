package model

type Asset struct {
	ID     string `gorm:"primaryKey"`
	Status string
	Type   string
	Name   string
	Addr   string
	Notes  string
	CaseID string
	Custom Custom `form:"-"`

	FirstSeen Time `gorm:"->"`
	LastSeen  Time `gorm:"->"`
	Events    int  `gorm:"->"`
}

func (store *Store) ListAssets(cid string) ([]Asset, error) {
	list := []Asset{}
	fsq := store.DB.Table("events").Joins("LEFT JOIN event_assets ON events.id = event_assets.event_id").Where("event_assets.asset_id = assets.id").Select("min(time)")
	lsq := store.DB.Table("events").Joins("LEFT JOIN event_assets ON events.id = event_assets.event_id").Where("event_assets.asset_id = assets.id").Select("max(time)")
	evq := store.DB.Table("events").Joins("LEFT JOIN event_assets ON events.id = event_assets.event_id").Where("event_assets.asset_id = assets.id").Select("count()")
	tx := store.DB.
		Select("*, (?) as first_seen, (?) as last_seen, (?) as events", fsq, lsq, evq).
		Where("case_id = ?", cid).
		Order("name asc, id asc").
		Find(&list)
	return list, tx.Error
}

func (store *Store) GetAsset(cid string, id string) (Asset, error) {
	obj := Asset{}
	fsq := store.DB.Table("events").Joins("LEFT JOIN event_assets ON events.id = event_assets.event_id").Where("event_assets.asset_id = assets.id").Select("min(time)")
	lsq := store.DB.Table("events").Joins("LEFT JOIN event_assets ON events.id = event_assets.event_id").Where("event_assets.asset_id = assets.id").Select("max(time)")
	evq := store.DB.Table("events").Joins("LEFT JOIN event_assets ON events.id = event_assets.event_id").Where("event_assets.asset_id = assets.id").Select("count()")
	tx := store.DB.
		Select("*, (?) as first_seen, (?) as last_seen, (?) as events", fsq, lsq, evq).
		First(&obj, "id = ? AND case_id = ?", id, cid)
	return obj, tx.Error
}

func (store *Store) GetAssetByName(cid string, name string) (Asset, error) {
	obj := Asset{}
	fsq := store.DB.Table("events").Joins("LEFT JOIN event_assets ON events.id = event_assets.event_id").Where("event_assets.asset_id = assets.id").Select("min(time)")
	lsq := store.DB.Table("events").Joins("LEFT JOIN event_assets ON events.id = event_assets.event_id").Where("event_assets.asset_id = assets.id").Select("max(time)")
	evq := store.DB.Table("events").Joins("LEFT JOIN event_assets ON events.id = event_assets.event_id").Where("event_assets.asset_id = assets.id").Select("count()")
	tx := store.DB.
		Select("*, (?) as first_seen, (?) as last_seen, (?) as events", fsq, lsq, evq).
		Where("case_id = ? and name = ?", cid, name).
		First(&obj)
	return obj, tx.Error
}

func (store *Store) SaveAsset(cid string, obj Asset) error {
	obj.CaseID = cid
	if err := store.assertCaseOwnership(&Asset{}, obj.ID, cid); err != nil {
		return err
	}
	return store.DB.Save(obj).Error
}

func (store *Store) DeleteAsset(cid string, id string) error {
	return store.Transaction(func(tx *Store) error {
		res := tx.DB.Delete(&Asset{}, "id = ? AND case_id = ?", id, cid)
		if res.Error != nil || res.RowsAffected == 0 {
			return res.Error
		}
		if err := tx.deleteObjectComments(cid, "assets", id); err != nil {
			return err
		}
		return tx.DeleteEnrichments("Asset", id)
	})
}
