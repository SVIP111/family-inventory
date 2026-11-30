package main

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
	"golang.org/x/crypto/bcrypt"
)

// Location 存放一个物资位置，支持父子层级（主卧 / 主卧衣柜 / 第一层）。
type Location struct {
	ID        string `json:"id"`
	ParentID  string `json:"parentId,omitempty"`
	Name      string `json:"name"`
	ImageFile string `json:"imageFile,omitempty"`
	ThumbFile string `json:"thumbFile,omitempty"`
	CreatedAt string `json:"createdAt"`
}

// Item 存放一件家庭物资。
type Item struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	Description  string   `json:"description"`
	LocationID   string   `json:"locationId"`
	LocationName string   `json:"locationName"`
	Quantity     int      `json:"quantity"`
	Barcode      string   `json:"barcode,omitempty"`
	Tags         []string `json:"tags,omitempty"`
	ImageFile    string   `json:"imageFile,omitempty"`
	ThumbFile    string   `json:"thumbFile,omitempty"`
	CreatedAt    string   `json:"createdAt"`
	UpdatedAt    string   `json:"updatedAt"`
}

// User 是登录账号；密码以 bcrypt 哈希存储，绝不落明文。
type User struct {
	ID           string `json:"id"`
	Username     string `json:"username"`
	PasswordHash string `json:"passwordHash"`
	CreatedAt    string `json:"createdAt"`
}

// dbFile 仅为兼容历史 data.json 的一次性迁移。
type dbFile struct {
	Locations []Location `json:"locations"`
	Items     []Item     `json:"items"`
	Users     []User     `json:"users,omitempty"`
}

// Store 基于 SQLite 的持久化存储；并发由数据库事务与 WAL 保证。
type Store struct {
	mu        sync.RWMutex // 仅用于迁移与本地缓存守卫
	db        *sql.DB
	dataDir   string
	dbPath    string
	uploadDir string
	thumbDir  string
}

var ErrNotFound = errors.New("not found")
var ErrConflict = errors.New("conflict")

func newID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func now() string { return time.Now().Format(time.RFC3339) }

// normalizeTags 解析逗号/顿号/分号/空格分隔的标签，去空白去重。
func normalizeTags(raw string) []string {
	parts := strings.FieldsFunc(raw, func(r rune) bool {
		switch r {
		case ',', '，', '、', ';', '；', ' ', '\t':
			return true
		}
		return false
	})
	seen := map[string]bool{}
	var out []string
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		key := strings.ToLower(p)
		if !seen[key] {
			seen[key] = true
			out = append(out, p)
		}
	}
	return out
}

const schemaSQL = `
CREATE TABLE IF NOT EXISTS locations (
  id         TEXT PRIMARY KEY,
  parent_id  TEXT NOT NULL DEFAULT '',
  name       TEXT NOT NULL,
  image_file TEXT NOT NULL DEFAULT '',
  thumb_file TEXT NOT NULL DEFAULT '',
  loc_path   TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_locations_parent ON locations(parent_id);

CREATE TABLE IF NOT EXISTS items (
  id            TEXT PRIMARY KEY,
  name          TEXT NOT NULL,
  description   TEXT NOT NULL DEFAULT '',
  location_id   TEXT NOT NULL DEFAULT '',
  location_name TEXT NOT NULL DEFAULT '',
  quantity      INTEGER NOT NULL DEFAULT 1,
  barcode       TEXT NOT NULL DEFAULT '',
  tags          TEXT NOT NULL DEFAULT '[]',
  tags_key      TEXT NOT NULL DEFAULT '',
  image_file    TEXT NOT NULL DEFAULT '',
  thumb_file    TEXT NOT NULL DEFAULT '',
  loc_path      TEXT NOT NULL DEFAULT '',
  search_text   TEXT NOT NULL DEFAULT '',
  created_at    TEXT NOT NULL,
  updated_at    TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_items_location ON items(location_id);
CREATE INDEX IF NOT EXISTS idx_items_updated ON items(updated_at);

CREATE TABLE IF NOT EXISTS users (
  id            TEXT PRIMARY KEY,
  username      TEXT NOT NULL,
  username_key  TEXT NOT NULL UNIQUE,
  password_hash TEXT NOT NULL,
  created_at    TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS sessions (
  token_hash TEXT PRIMARY KEY,
  username   TEXT NOT NULL,
  created_at TEXT NOT NULL,
  expires_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_sessions_expires ON sessions(expires_at);

CREATE TABLE IF NOT EXISTS tags (
  name_key TEXT PRIMARY KEY,
  name     TEXT NOT NULL
);
`

func NewStore(dataDir string) (*Store, error) {
	s := &Store{
		dataDir:   dataDir,
		dbPath:    filepath.Join(dataDir, "inventory.db"),
		uploadDir: filepath.Join(dataDir, "uploads"),
		thumbDir:  filepath.Join(dataDir, "uploads", "thumbs"),
	}
	if err := os.MkdirAll(s.uploadDir, 0o755); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(s.thumbDir, 0o755); err != nil {
		return nil, err
	}

	dsn := "file:" + s.dbPath + "?_pragma=busy_timeout(8000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(8)
	db.SetMaxIdleConns(8)
	db.SetConnMaxLifetime(0)
	if err := db.Ping(); err != nil {
		return nil, err
	}
	if _, err := db.Exec(schemaSQL); err != nil {
		return nil, err
	}
	s.db = db

	if err := s.importLegacyJSON(); err != nil {
		return nil, err
	}
	if err := s.rebuildLocationPaths(); err != nil {
		return nil, err
	}
	_ = s.CleanupSessions()
	return s, nil
}

func (s *Store) Close() error {
	if s.db == nil {
		return nil
	}
	return s.db.Close()
}

func (s *Store) UploadDir() string  { return s.uploadDir }
func (s *Store) ThumbDir() string   { return s.thumbDir }
func (s *Store) DataDir() string    { return s.dataDir }
func (s *Store) DatabasePath() string { return s.dbPath }

// importLegacyJSON 把旧版 data.json 一次性导入 SQLite，成功后改名保留备份。
func (s *Store) importLegacyJSON() error {
	legacy := filepath.Join(s.dataDir, "data.json")
	raw, err := os.ReadFile(legacy)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return os.Rename(legacy, legacy+".legacy")
	}
	var old dbFile
	if err := json.Unmarshal(raw, &old); err != nil {
		return fmt.Errorf("旧数据 data.json 解析失败：%w", err)
	}

	var count int
	if err := s.db.QueryRow(`SELECT (SELECT COUNT(*) FROM items)+(SELECT COUNT(*) FROM locations)+(SELECT COUNT(*) FROM users)`).Scan(&count); err != nil {
		return err
	}
	if count > 0 {
		// 库中已有数据：不再重复导入，仅把旧文件改名以免反复读取。
		return os.Rename(legacy, legacy+".legacy")
	}
	if len(old.Items) == 0 && len(old.Locations) == 0 && len(old.Users) == 0 {
		return os.Rename(legacy, legacy+".legacy")
	}

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	for _, l := range old.Locations {
		if _, err := tx.Exec(`INSERT OR REPLACE INTO locations(id,parent_id,name,image_file,thumb_file,created_at) VALUES(?,?,?,?,?,?)`,
			l.ID, l.ParentID, l.Name, l.ImageFile, l.ThumbFile, orNow(l.CreatedAt)); err != nil {
			tx.Rollback()
			return err
		}
	}
	for _, it := range old.Items {
		if it.Quantity <= 0 {
			it.Quantity = 1
		}
		tags := normalizeTags(strings.Join(it.Tags, ","))
		if _, err := tx.Exec(`INSERT OR REPLACE INTO items(id,name,description,location_id,location_name,quantity,barcode,tags,tags_key,image_file,thumb_file,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			it.ID, it.Name, it.Description, it.LocationID, it.LocationName, it.Quantity, it.Barcode,
			encodeTags(tags), tagsKey(tags), it.ImageFile, it.ThumbFile, orNow(it.CreatedAt), orNow(it.UpdatedAt)); err != nil {
			tx.Rollback()
			return err
		}
	}
	for _, u := range old.Users {
		if _, err := tx.Exec(`INSERT OR REPLACE INTO users(id,username,username_key,password_hash,created_at) VALUES(?,?,?,?,?)`,
			u.ID, u.Username, strings.ToLower(u.Username), u.PasswordHash, orNow(u.CreatedAt)); err != nil {
			tx.Rollback()
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return os.Rename(legacy, legacy+".legacy")
}

func orNow(v string) string {
	if strings.TrimSpace(v) == "" {
		return now()
	}
	return v
}

// ---------- 位置 ----------

func locationPathMap(locs []Location) map[string]string {
	byID := make(map[string]Location, len(locs))
	for _, l := range locs {
		byID[l.ID] = l
	}
	out := make(map[string]string, len(locs))
	var build func(id string, depth int) string
	build = func(id string, depth int) string {
		if v, ok := out[id]; ok {
			return v
		}
		l, ok := byID[id]
		if !ok || depth > len(locs) {
			return ""
		}
		var path string
		if l.ParentID == "" || l.ParentID == id {
			path = l.Name
		} else {
			parent := build(l.ParentID, depth+1)
			if parent == "" {
				path = l.Name
			} else {
				path = parent + " / " + l.Name
			}
		}
		out[id] = path
		return path
	}
	for _, l := range locs {
		build(l.ID, 0)
	}
	return out
}

func (s *Store) allLocations() ([]Location, error) {
	rows, err := s.db.Query(`SELECT id,parent_id,name,image_file,thumb_file,created_at FROM locations ORDER BY parent_id, name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Location, 0, 64)
	for rows.Next() {
		var l Location
		if err := rows.Scan(&l.ID, &l.ParentID, &l.Name, &l.ImageFile, &l.ThumbFile, &l.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// rebuildLocationPaths 重算位置与物品的冗余检索列（路径、检索文本、标签键），
// 保证迁移导入或父级路径变化后筛选与搜索仍然准确。
func (s *Store) rebuildLocationPaths() error {
	locs, err := s.allLocations()
	if err != nil {
		return err
	}
	paths := locationPathMap(locs)

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	for _, l := range locs {
		if _, err := tx.Exec(`UPDATE locations SET loc_path=? WHERE id=? AND loc_path<>?`, paths[l.ID], l.ID, paths[l.ID]); err != nil {
			tx.Rollback()
			return err
		}
	}

	rows, err := tx.Query(`SELECT id,name,description,location_id,location_name,barcode,tags FROM items`)
	if err != nil {
		tx.Rollback()
		return err
	}
	type fix struct {
		id      string
		locPath string
		search  string
		key     string
	}
	var fixes []fix
	for rows.Next() {
		var id, name, desc, locID, locName, barcode, rawTags string
		if err := rows.Scan(&id, &name, &desc, &locID, &locName, &barcode, &rawTags); err != nil {
			rows.Close()
			tx.Rollback()
			return err
		}
		tags := decodeTags(rawTags)
		it := Item{Name: name, Description: desc, LocationID: locID, LocationName: locName, Barcode: barcode, Tags: tags}
		locPath := paths[locID]
		fixes = append(fixes, fix{
			id:      id,
			locPath: strings.ToLower(locPath),
			search:  searchText(it, locPath),
			key:     tagsKey(tags),
		})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		tx.Rollback()
		return err
	}
	for _, f := range fixes {
		if _, err := tx.Exec(`UPDATE items SET loc_path=?, search_text=?, tags_key=? WHERE id=?`, f.locPath, f.search, f.key, f.id); err != nil {
			tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) ListLocations() []Location {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out, err := s.allLocations()
	if err != nil {
		return []Location{}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ParentID != out[j].ParentID {
			return out[i].ParentID < out[j].ParentID
		}
		return out[i].Name < out[j].Name
	})
	return out
}

func (s *Store) locationByID(id string) (Location, bool) {
	var l Location
	err := s.db.QueryRow(`SELECT id,parent_id,name,image_file,thumb_file,created_at FROM locations WHERE id=?`, id).
		Scan(&l.ID, &l.ParentID, &l.Name, &l.ImageFile, &l.ThumbFile, &l.CreatedAt)
	if err != nil {
		return Location{}, false
	}
	return l, true
}

// LocationByID 按 ID 查询位置。
func (s *Store) LocationByID(id string) (Location, bool) {
	return s.locationByID(id)
}

func (s *Store) pathOf(id string) string {
	locs, err := s.allLocations()
	if err != nil {
		return ""
	}
	return locationPathMap(locs)[id]
}

// AddLocation 在指定父位置下创建子位置；parentID 为空则为根位置。同名仅在同级判重。
func (s *Store) AddLocation(name, parentID, imageFile string) (Location, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return Location{}, fmt.Errorf("位置名称不能为空")
	}
	if parentID != "" {
		if _, ok := s.locationByID(parentID); !ok {
			return Location{}, fmt.Errorf("父位置不存在")
		}
	}
	var dup int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM locations WHERE parent_id=? AND lower(name)=?`, parentID, strings.ToLower(name)).Scan(&dup); err != nil {
		return Location{}, err
	}
	if dup > 0 {
		return Location{}, fmt.Errorf("同级位置已存在：%s", name)
	}
	loc := Location{ID: newID(), ParentID: parentID, Name: name, ImageFile: imageFile, CreatedAt: now()}
	path := name
	if parentID != "" {
		parent := s.pathOf(parentID)
		if parent != "" {
			path = parent + " / " + name
		}
	}
	if _, err := s.db.Exec(`INSERT INTO locations(id,parent_id,name,image_file,thumb_file,loc_path,created_at) VALUES(?,?,?,?,?,?,?)`,
		loc.ID, loc.ParentID, loc.Name, loc.ImageFile, loc.ThumbFile, path, loc.CreatedAt); err != nil {
		return Location{}, err
	}
	return loc, nil
}

// UpdateLocationImage 替换位置布局图；keepImage 为 true 时保留原图。
func (s *Store) UpdateLocationImage(id, imageFile, thumbFile string, keepImage bool) (Location, error) {
	old, ok := s.locationByID(id)
	if !ok {
		return Location{}, ErrNotFound
	}
	if !keepImage {
		old.ImageFile = imageFile
		old.ThumbFile = thumbFile
	}
	res, err := s.db.Exec(`UPDATE locations SET image_file=?, thumb_file=? WHERE id=?`, old.ImageFile, old.ThumbFile, id)
	if err != nil {
		return Location{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return Location{}, ErrNotFound
	}
	return old, nil
}

// DeleteLocation 删除位置；存在物品引用或子位置时拒绝。返回被删记录便于清理图片。
// RenameLocation 重命名位置，并同步刷新该位置及其子树下所有物品的
// 显示名（location_name）与冗余检索列（loc_path / search_text），
// 保证物品列表、搜索和各维度筛选都立即反映新名称。
func (s *Store) RenameLocation(id, newName string) (Location, int, error) {
	newName = strings.TrimSpace(newName)
	if newName == "" {
		return Location{}, 0, fmt.Errorf("位置名称不能为空")
	}
	old, ok := s.locationByID(id)
	if !ok {
		return Location{}, 0, ErrNotFound
	}
	if old.Name == newName {
		return old, 0, nil
	}
	var dup int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM locations WHERE parent_id=? AND lower(name)=? AND id<>?`,
		old.ParentID, strings.ToLower(newName), id).Scan(&dup); err != nil {
		return Location{}, 0, err
	}
	if dup > 0 {
		return Location{}, 0, fmt.Errorf("%w: 同级位置已存在：%s", ErrConflict, newName)
	}
	if _, err := s.db.Exec(`UPDATE locations SET name=? WHERE id=?`, newName, id); err != nil {
		return Location{}, 0, err
	}
	// 物品冗余的显示名跟随所属位置的新名称（父级改名时子位置物品的叶子名不变，这里统一按库内当前名称回填）。
	if _, err := s.db.Exec(`UPDATE items SET location_name=COALESCE((SELECT l.name FROM locations l WHERE l.id=items.location_id), location_name) WHERE location_id<>''`); err != nil {
		return Location{}, 0, err
	}
	if err := s.rebuildLocationPaths(); err != nil {
		return Location{}, 0, err
	}
	var affected int
	subtree := s.descendantIDs(id)
	ids := make([]string, 0, len(subtree))
	for k := range subtree {
		ids = append(ids, k)
	}
	sort.Strings(ids)
	ph := make([]string, len(ids))
	args := make([]any, 0, len(ids))
	for i, k := range ids {
		ph[i] = "?"
		args = append(args, k)
	}
	if len(ids) > 0 {
		_ = s.db.QueryRow(`SELECT COUNT(*) FROM items WHERE location_id IN (`+strings.Join(ph, ",")+`)`, args...).Scan(&affected)
	}
	loc, _ := s.locationByID(id)
	return loc, affected, nil
}

func (s *Store) DeleteLocation(id string) (Location, error) {
	var refs int
	if err := s.db.QueryRow(`SELECT (SELECT COUNT(*) FROM items WHERE location_id=?)+(SELECT COUNT(*) FROM locations WHERE parent_id=?)`, id, id).Scan(&refs); err != nil {
		return Location{}, err
	}
	if refs > 0 {
		var itemCnt int
		_ = s.db.QueryRow(`SELECT COUNT(*) FROM items WHERE location_id=?`, id).Scan(&itemCnt)
		if itemCnt > 0 {
			return Location{}, fmt.Errorf("%w: 该位置下仍有物品，无法删除", ErrConflict)
		}
		return Location{}, fmt.Errorf("%w: 该位置下仍有子位置，无法删除", ErrConflict)
	}
	old, ok := s.locationByID(id)
	if !ok {
		return Location{}, ErrNotFound
	}
	if _, err := s.db.Exec(`DELETE FROM locations WHERE id=?`, id); err != nil {
		return Location{}, err
	}
	return old, nil
}

func (s *Store) descendantIDs(root string) map[string]bool {
	locs, err := s.allLocations()
	if err != nil {
		return map[string]bool{root: true}
	}
	out := map[string]bool{root: true}
	for i := 0; i < len(locs); i++ { // 反复扫描直到不再扩展（层级通常很浅）
		changed := false
		for _, l := range locs {
			if out[l.ParentID] && !out[l.ID] {
				out[l.ID] = true
				changed = true
			}
		}
		if !changed {
			break
		}
	}
	return out
}

// pathKey 归一化路径用于比较：去掉所有空白，兼容「主卧/衣柜」与「主卧 / 衣柜」写法。
func pathKey(s string) string {
	return strings.ReplaceAll(strings.TrimSpace(s), " ", "")
}

// resolveLocation 按 ID 解析位置；ID 为空时按完整路径或根级名称查找，都未命中则新建。
func (s *Store) resolveLocation(id, name string) (Location, error) {
	if id != "" {
		if loc, ok := s.locationByID(id); ok {
			return loc, nil
		}
		return Location{}, fmt.Errorf("所选位置不存在")
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return Location{}, fmt.Errorf("位置不能为空")
	}
	key := pathKey(name)
	locs, err := s.allLocations()
	if err != nil {
		return Location{}, err
	}
	paths := locationPathMap(locs)
	for _, l := range locs {
		if pathKey(paths[l.ID]) == key {
			return l, nil
		}
	}
	for _, l := range locs {
		if l.ParentID == "" && strings.EqualFold(l.Name, name) {
			return l, nil
		}
	}
	return s.resolveOrCreatePath(name), nil
}

// resolveOrCreatePath 按 "/" 逐级查找位置，缺失的节点自动创建。如「主卧 / 衣柜」。
func (s *Store) resolveOrCreatePath(name string) Location {
	parts := []string{}
	for _, p := range strings.Split(name, "/") {
		p = strings.TrimSpace(p)
		if p != "" {
			parts = append(parts, p)
		}
	}
	var parentID string
	var cur Location
	for _, p := range parts {
		var found Location
		err := s.db.QueryRow(`SELECT id,parent_id,name,image_file,thumb_file,created_at FROM locations WHERE parent_id=? AND lower(name)=?`,
			parentID, strings.ToLower(p)).
			Scan(&found.ID, &found.ParentID, &found.Name, &found.ImageFile, &found.ThumbFile, &found.CreatedAt)
		if err == nil {
			cur = found
			parentID = cur.ID
			continue
		}
		loc, err := s.AddLocation(p, parentID, "")
		if err != nil {
			return cur
		}
		cur = loc
		parentID = loc.ID
	}
	return cur
}

// ---------- 物品 ----------

type ItemFilter struct {
	LocationID   string
	LocationName string
	Tag          string
	Query        string
}

func encodeTags(tags []string) string {
	if len(tags) == 0 {
		return "[]"
	}
	raw, err := json.Marshal(tags)
	if err != nil {
		return "[]"
	}
	return string(raw)
}

func decodeTags(raw string) []string {
	if strings.TrimSpace(raw) == "" || raw == "[]" {
		return nil
	}
	var tags []string
	if err := json.Unmarshal([]byte(raw), &tags); err != nil {
		return nil
	}
	return tags
}

// tagsKey 生成「|a|b|」形式的检索键，便于整词精确匹配而不误伤「a1」。
func tagsKey(tags []string) string {
	if len(tags) == 0 {
		return ""
	}
	var b strings.Builder
	for _, t := range tags {
		b.WriteString("|")
		b.WriteString(strings.ToLower(t))
	}
	b.WriteString("|")
	return b.String()
}

func searchText(it Item, locPath string) string {
	return strings.ToLower(strings.Join([]string{
		it.Name, it.Description, locPath, it.LocationName, it.Barcode, strings.Join(it.Tags, " "),
	}, " "))
}

type itemRow struct {
	ID           string
	Name         string
	Description  string
	LocationID   string
	LocationName string
	Quantity     int
	Barcode      string
	Tags         string
	ImageFile    string
	ThumbFile    string
	CreatedAt    string
	UpdatedAt    string
}

func (r *itemRow) item() Item {
	return Item{
		ID: r.ID, Name: r.Name, Description: r.Description, LocationID: r.LocationID,
		LocationName: r.LocationName, Quantity: r.Quantity, Barcode: r.Barcode,
		Tags: decodeTags(r.Tags), ImageFile: r.ImageFile, ThumbFile: r.ThumbFile,
		CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
	}
}

const itemColumns = `id,name,description,location_id,location_name,quantity,barcode,tags,image_file,thumb_file,created_at,updated_at`

func scanItemRow(sc interface{ Scan(...any) error }) (Item, error) {
	var r itemRow
	if err := sc.Scan(&r.ID, &r.Name, &r.Description, &r.LocationID, &r.LocationName, &r.Quantity,
		&r.Barcode, &r.Tags, &r.ImageFile, &r.ThumbFile, &r.CreatedAt, &r.UpdatedAt); err != nil {
		return Item{}, err
	}
	return r.item(), nil
}

func (s *Store) ListItems(f ItemFilter) []Item {
	q := strings.ToLower(strings.TrimSpace(f.Query))
	locName := strings.ToLower(strings.TrimSpace(f.LocationName))
	tag := strings.ToLower(strings.TrimSpace(f.Tag))

	conds := make([]string, 0, 3)
	args := make([]any, 0, 4)

	if f.LocationID != "" {
		subtree := s.descendantIDs(f.LocationID)
		ids := make([]string, 0, len(subtree))
		for id := range subtree {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		ph := make([]string, len(ids))
		for i, id := range ids {
			ph[i] = "?"
			args = append(args, id)
		}
		conds = append(conds, "location_id IN ("+strings.Join(ph, ",")+")")
	}
	if locName != "" {
		conds = append(conds, "(instr(lower(location_name), ?) > 0 OR instr(loc_path, ?) > 0)")
		args = append(args, locName, locName)
	}
	if tag != "" {
		conds = append(conds, "instr(tags_key, ?) > 0")
		args = append(args, "|"+tag+"|")
	}
	if q != "" {
		conds = append(conds, "instr(search_text, ?) > 0")
		args = append(args, q)
	}

	query := `SELECT ` + itemColumns + ` FROM items`
	if len(conds) > 0 {
		query += " WHERE " + strings.Join(conds, " AND ")
	}
	query += " ORDER BY updated_at DESC"

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return []Item{}
	}
	defer rows.Close()
	out := make([]Item, 0, 128)
	for rows.Next() {
		it, err := scanItemRow(rows)
		if err != nil {
			return []Item{}
		}
		out = append(out, it)
	}
	return out
}

// AllTags 返回全部标签：物品上实际使用的 + 标签管理里手动新增的（按名称排序、忽略大小写去重）。
func (s *Store) AllTags() []string {
	seen := map[string]string{}
	rows, err := s.db.Query(`SELECT tags FROM items`)
	if err == nil {
		for rows.Next() {
			var raw string
			if err := rows.Scan(&raw); err != nil {
				continue
			}
			for _, t := range decodeTags(raw) {
				key := strings.ToLower(t)
				if _, ok := seen[key]; !ok {
					seen[key] = t
				}
			}
		}
		rows.Close()
	}
	rows2, err := s.db.Query(`SELECT name FROM tags`)
	if err == nil {
		for rows2.Next() {
			var name string
			if err := rows2.Scan(&name); err != nil {
				continue
			}
			key := strings.ToLower(name)
			if _, ok := seen[key]; !ok {
				seen[key] = name
			}
		}
		rows2.Close()
	}
	out := make([]string, 0, len(seen))
	for _, v := range seen {
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

// tagExists 判断标签是否已存在（物品上用到，或标签管理里新增过）。
func (s *Store) tagExists(tx *sql.Tx, name string) (bool, error) {
	key := "|" + strings.ToLower(name) + "|"
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM items WHERE instr(tags_key, ?) > 0`, key).Scan(&n); err != nil {
		return false, err
	}
	if n > 0 {
		return true, nil
	}
	if err := tx.QueryRow(`SELECT COUNT(*) FROM tags WHERE name_key=?`, strings.ToLower(name)).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}

// CreateTag 新增一个暂无物品使用的标签，便于先建标签再录物品。
func (s *Store) CreateTag(name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return fmt.Errorf("标签名称不能为空")
	}
	if len([]rune(name)) > 50 {
		return fmt.Errorf("标签名称最长 50 个字符")
	}
	if strings.Contains(name, "|") {
		return fmt.Errorf("标签名称不能包含竖线字符")
	}
	key := strings.ToLower(name)
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	exists, err := s.tagExists(tx, name)
	if err != nil {
		tx.Rollback()
		return err
	}
	if exists {
		tx.Rollback()
		return fmt.Errorf("%w: 标签已存在：%s", ErrConflict, name)
	}
	if _, err := tx.Exec(`INSERT INTO tags(name_key,name) VALUES(?,?)`, key, name); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

// rewriteTags 遍历全部物品，按 mutate 改写标签数组；返回被修改的物品数。
func (s *Store) rewriteTags(mutate func(tags []string) ([]string, bool)) (int, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	rows, err := tx.Query(`SELECT id,name,description,location_id,location_name,quantity,barcode,tags,loc_path FROM items`)
	if err != nil {
		tx.Rollback()
		return 0, err
	}
	type upd struct {
		id, tags, key, search string
	}
	var todo []upd
	changed := 0
	for rows.Next() {
		var id, name, desc, locID, locName, barcode, raw, locPath string
		var qty int
		if err := rows.Scan(&id, &name, &desc, &locID, &locName, &qty, &barcode, &raw, &locPath); err != nil {
			rows.Close()
			tx.Rollback()
			return 0, err
		}
		out, ok := mutate(decodeTags(raw))
		if !ok {
			continue
		}
		it := Item{Name: name, Description: desc, LocationID: locID, LocationName: locName, Quantity: qty, Barcode: barcode, Tags: out}
		todo = append(todo, upd{
			id:     id,
			tags:   encodeTags(out),
			key:    tagsKey(out),
			search: searchText(it, locPath),
		})
		changed++
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		tx.Rollback()
		return 0, err
	}
	for _, u := range todo {
		if _, err := tx.Exec(`UPDATE items SET tags=?, tags_key=?, search_text=? WHERE id=?`, u.tags, u.key, u.search, u.id); err != nil {
			tx.Rollback()
			return 0, err
		}
	}
	return changed, tx.Commit()
}

// RenameTag 把所有物品上的旧标签改名为新标签；新标签与既有标签同名时自动合并去重。
// 未找到旧标签时返回 ErrNotFound。
func (s *Store) RenameTag(oldName, newName string) error {
	oldName = strings.TrimSpace(oldName)
	newName = strings.TrimSpace(newName)
	if oldName == "" {
		return fmt.Errorf("原标签不能为空")
	}
	if newName == "" {
		return fmt.Errorf("新标签不能为空")
	}
	if strings.EqualFold(oldName, newName) {
		return nil
	}
	changed, err := s.rewriteTags(func(tags []string) ([]string, bool) {
		hit := false
		seen := map[string]bool{}
		out := make([]string, 0, len(tags))
		for _, t := range tags {
			if strings.EqualFold(t, oldName) {
				t = newName
				hit = true
			}
			k := strings.ToLower(t)
			if !seen[k] {
				seen[k] = true
				out = append(out, t)
			}
		}
		return out, hit
	})
	if err != nil {
		return err
	}

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	// 标签注册表同步：旧条目改名（与新条目冲突时删旧）。
	var registered int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM tags WHERE name_key=?`, strings.ToLower(oldName)).Scan(&registered); err != nil {
		tx.Rollback()
		return err
	}
	if _, err := tx.Exec(`DELETE FROM tags WHERE name_key=?`, strings.ToLower(newName)); err != nil {
		tx.Rollback()
		return err
	}
	if _, err := tx.Exec(`UPDATE tags SET name=?, name_key=? WHERE name_key=?`,
		newName, strings.ToLower(newName), strings.ToLower(oldName)); err != nil {
		tx.Rollback()
		return err
	}
	if changed > 0 || registered > 0 {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO tags(name_key,name) VALUES(?,?)`, strings.ToLower(newName), newName); err != nil {
			tx.Rollback()
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if changed == 0 && registered == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteTag 删除标签：从所有物品上移除该标签并刷新检索列，同时清理标签注册表。
// 返回被影响的物品数；标签不存在时返回 ErrNotFound。
func (s *Store) DeleteTag(name string) (int, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return 0, fmt.Errorf("标签名称不能为空")
	}
	changed, err := s.rewriteTags(func(tags []string) ([]string, bool) {
		hit := false
		out := make([]string, 0, len(tags))
		for _, t := range tags {
			if strings.EqualFold(t, name) {
				hit = true
				continue
			}
			out = append(out, t)
		}
		return out, hit
	})
	if err != nil {
		return 0, err
	}
	res, err := s.db.Exec(`DELETE FROM tags WHERE name_key=?`, strings.ToLower(name))
	if err != nil {
		return 0, err
	}
	removed, _ := res.RowsAffected()
	if changed == 0 && removed == 0 {
		return 0, ErrNotFound
	}
	return changed, nil
}

// SummarySegment 是汇总饼图的一个分片：Count 为物品件数，Quantity 为数量合计。
type SummarySegment struct {
	Name     string `json:"name"`
	Count    int    `json:"count"`
	Quantity int    `json:"quantity"`
}

// TopItem 是数量排行中的一件物品。
type TopItem struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Quantity int    `json:"quantity"`
	Location string `json:"location"`
}

// SummaryResult 是仪表盘汇总数据：位置 / 标签分布 + 数量 Top 物品。
type SummaryResult struct {
	ByLocation []SummarySegment `json:"byLocation"`
	ByTag      []SummarySegment `json:"byTag"`
	TopItems   []TopItem        `json:"topItems"`
}

// Summary 按位置、按标签汇总全部物品，并给出数量最高的前 10 件物品；
// 无位置归入「未分配位置」，无标签归入「无标签」。
func (s *Store) Summary() SummaryResult {
	locs, _ := s.allLocations()
	paths := locationPathMap(locs)

	rows, err := s.db.Query(`SELECT id,name,quantity,location_id,tags FROM items`)
	if err != nil {
		return SummaryResult{ByLocation: []SummarySegment{}, ByTag: []SummarySegment{}, TopItems: []TopItem{}}
	}
	defer rows.Close()

	locMap := map[string]*SummarySegment{}
	tagMap := map[string]*SummarySegment{}
	add := func(m map[string]*SummarySegment, name string, qty int) {
		seg, ok := m[name]
		if !ok {
			seg = &SummarySegment{Name: name}
			m[name] = seg
		}
		seg.Count++
		seg.Quantity += qty
	}

	var topPool []TopItem
	for rows.Next() {
		var id, name, rawTags, locID string
		var qty int
		if err := rows.Scan(&id, &name, &qty, &locID, &rawTags); err != nil {
			continue
		}
		locName := paths[locID]
		if locName == "" {
			locName = "未分配位置"
		}
		add(locMap, locName, qty)
		tags := decodeTags(rawTags)
		if len(tags) == 0 {
			add(tagMap, "无标签", qty)
		} else {
			for _, t := range tags {
				add(tagMap, t, qty)
			}
		}
		topPool = append(topPool, TopItem{ID: id, Name: name, Quantity: qty, Location: locName})
	}

	toSlice := func(m map[string]*SummarySegment) []SummarySegment {
		out := make([]SummarySegment, 0, len(m))
		for _, seg := range m {
			out = append(out, *seg)
		}
		sort.Slice(out, func(i, j int) bool {
			if out[i].Count != out[j].Count {
				return out[i].Count > out[j].Count
			}
			return out[i].Name < out[j].Name
		})
		return out
	}

	sort.Slice(topPool, func(i, j int) bool {
		if topPool[i].Quantity != topPool[j].Quantity {
			return topPool[i].Quantity > topPool[j].Quantity
		}
		return topPool[i].Name < topPool[j].Name
	})
	if len(topPool) > 10 {
		topPool = topPool[:10]
	}

	return SummaryResult{
		ByLocation: toSlice(locMap),
		ByTag:      toSlice(tagMap),
		TopItems:   topPool,
	}
}

func (s *Store) GetItem(id string) (Item, error) {
	row := s.db.QueryRow(`SELECT `+itemColumns+` FROM items WHERE id=?`, id)
	it, err := scanItemRow(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Item{}, ErrNotFound
		}
		return Item{}, err
	}
	return it, nil
}

// insertItem 写入一行物品，同时算好冗余检索列。
func (s *Store) insertItem(it Item) error {
	locPath := s.pathOf(it.LocationID)
	_, err := s.db.Exec(`INSERT INTO items(id,name,description,location_id,location_name,quantity,barcode,tags,tags_key,image_file,thumb_file,loc_path,search_text,created_at,updated_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		it.ID, it.Name, it.Description, it.LocationID, it.LocationName, it.Quantity, it.Barcode,
		encodeTags(it.Tags), tagsKey(it.Tags), it.ImageFile, it.ThumbFile,
		strings.ToLower(locPath), searchText(it, locPath), it.CreatedAt, it.UpdatedAt)
	return err
}

func (s *Store) AddItem(in Item, imageFile, thumbFile string) (Item, error) {
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" {
		return Item{}, fmt.Errorf("物品名称不能为空")
	}
	loc, err := s.resolveLocation(in.LocationID, in.LocationName)
	if err != nil {
		return Item{}, err
	}
	if in.Quantity <= 0 {
		in.Quantity = 1
	}
	ts := now()
	in.ID = newID()
	in.LocationID = loc.ID
	in.LocationName = loc.Name
	in.Barcode = strings.TrimSpace(in.Barcode)
	in.Tags = normalizeTags(strings.Join(in.Tags, ","))
	in.ImageFile = imageFile
	in.ThumbFile = thumbFile
	in.CreatedAt = ts
	in.UpdatedAt = ts
	if err := s.insertItem(in); err != nil {
		return Item{}, err
	}
	return in, nil
}

func (s *Store) UpdateItem(id string, in Item, imageFile, thumbFile string, keepImage bool) (Item, error) {
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" {
		return Item{}, fmt.Errorf("物品名称不能为空")
	}
	old, err := s.GetItem(id)
	if err != nil {
		return Item{}, err
	}
	loc, err := s.resolveLocation(in.LocationID, in.LocationName)
	if err != nil {
		return Item{}, err
	}
	if in.Quantity <= 0 {
		in.Quantity = 1
	}
	old.Name = in.Name
	old.Description = in.Description
	old.LocationID = loc.ID
	old.LocationName = loc.Name
	old.Quantity = in.Quantity
	old.Barcode = strings.TrimSpace(in.Barcode)
	old.Tags = normalizeTags(strings.Join(in.Tags, ","))
	old.UpdatedAt = now()
	if !keepImage {
		old.ImageFile = imageFile
		old.ThumbFile = thumbFile
	}
	locPath := s.pathOf(old.LocationID)
	res, err := s.db.Exec(`UPDATE items SET name=?, description=?, location_id=?, location_name=?, quantity=?, barcode=?, tags=?, tags_key=?, image_file=?, thumb_file=?, loc_path=?, search_text=?, updated_at=? WHERE id=?`,
		old.Name, old.Description, old.LocationID, old.LocationName, old.Quantity, old.Barcode,
		encodeTags(old.Tags), tagsKey(old.Tags), old.ImageFile, old.ThumbFile,
		strings.ToLower(locPath), searchText(old, locPath), old.UpdatedAt, id)
	if err != nil {
		return Item{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return Item{}, ErrNotFound
	}
	return old, nil
}

func (s *Store) DeleteItem(id string) (Item, error) {
	old, err := s.GetItem(id)
	if err != nil {
		return Item{}, err
	}
	if _, err := s.db.Exec(`DELETE FROM items WHERE id=?`, id); err != nil {
		return Item{}, err
	}
	return old, nil
}

// BatchEdit 描述一次批量修改：是否改位置 + 标签操作方式（空表示不改标签）。
type BatchEdit struct {
	MoveLocation bool
	LocationID   string
	LocationName string
	TagsMode     string // add / remove / set
	Tags         []string
}

// BatchEditItems 批量修改所选物品的位置与标签，返回实际更新的物品数。
// 位置按 ID 或完整路径解析（路径不存在会自动逐级创建）；标签支持添加 / 移除 / 替换为（替换为空即清空标签）。
func (s *Store) BatchEditItems(ids []string, e BatchEdit) (int, error) {
	ids = normalizeIDs(ids)
	if len(ids) == 0 {
		return 0, fmt.Errorf("未选择任何物品")
	}
	mode := strings.ToLower(strings.TrimSpace(e.TagsMode))
	switch mode {
	case "", "add", "remove", "set":
	default:
		return 0, fmt.Errorf("标签操作仅支持添加 / 移除 / 替换")
	}
	newTags := normalizeTags(strings.Join(e.Tags, ","))
	if mode != "" && mode != "set" && len(newTags) == 0 {
		return 0, fmt.Errorf("请选择要处理的标签")
	}
	var loc Location
	locPath := ""
	if e.MoveLocation {
		l, err := s.resolveLocation(e.LocationID, e.LocationName)
		if err != nil {
			return 0, err
		}
		loc = l
		locPath = strings.ToLower(s.pathOf(loc.ID))
	}

	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	updated := 0
	for _, id := range ids {
		var name, desc, locID, locName, barcode, raw, curPath, imageFile, thumbFile, createdAt, updatedAt string
		var qty int
		err := tx.QueryRow(`SELECT name,description,location_id,location_name,quantity,barcode,tags,loc_path,image_file,thumb_file,created_at,updated_at FROM items WHERE id=?`, id).
			Scan(&name, &desc, &locID, &locName, &qty, &barcode, &raw, &curPath, &imageFile, &thumbFile, &createdAt, &updatedAt)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			tx.Rollback()
			return updated, err
		}
		it := Item{
			ID: id, Name: name, Description: desc, LocationID: locID, LocationName: locName,
			Quantity: qty, Barcode: barcode, Tags: decodeTags(raw), ImageFile: imageFile, ThumbFile: thumbFile,
			CreatedAt: createdAt,
		}
		if e.MoveLocation {
			it.LocationID = loc.ID
			it.LocationName = loc.Name
			curPath = locPath
		}
		switch mode {
		case "add":
			it.Tags = dedupeTagsFold(append(it.Tags, newTags...))
		case "remove":
			drop := map[string]bool{}
			for _, t := range newTags {
				drop[strings.ToLower(t)] = true
			}
			kept := make([]string, 0, len(it.Tags))
			for _, t := range it.Tags {
				if !drop[strings.ToLower(t)] {
					kept = append(kept, t)
				}
			}
			it.Tags = kept
		case "set":
			it.Tags = dedupeTagsFold(newTags)
		}
		ts := now()
		if _, err := tx.Exec(`UPDATE items SET location_id=?,location_name=?,tags=?,tags_key=?,loc_path=?,search_text=?,updated_at=? WHERE id=?`,
			it.LocationID, it.LocationName, encodeTags(it.Tags), tagsKey(it.Tags), curPath, searchText(it, curPath), ts, id); err != nil {
			tx.Rollback()
			return updated, err
		}
		updated++
	}
	if err := tx.Commit(); err != nil {
		return updated, err
	}
	return updated, nil
}

// dedupeTagsFold 忽略大小写去重，保留先出现的写法。
func dedupeTagsFold(tags []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(tags))
	for _, t := range tags {
		k := strings.ToLower(strings.TrimSpace(t))
		if k == "" || seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, strings.TrimSpace(t))
	}
	return out
}

// normalizeIDs 去掉空值与重复的 ID，保持顺序。
func normalizeIDs(ids []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

// ---------- 账号 ----------
// UserCount 返回已注册账号数量。
func (s *Store) UserCount() int {
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&n); err != nil {
		return 0
	}
	return n
}

// RegisterUser 注册首个账号；系统已有账号时拒绝（ErrConflict）。
func (s *Store) RegisterUser(username, password string) (User, error) {
	username = strings.TrimSpace(username)
	if r := []rune(username); len(r) < 2 || len(r) > 30 {
		return User{}, fmt.Errorf("用户名长度需为 2–30 个字符")
	}
	if len(password) < 6 || len(password) > 64 {
		return User{}, fmt.Errorf("密码长度需为 6–64 个字符")
	}
	if s.UserCount() > 0 {
		return User{}, fmt.Errorf("%w: 系统已存在账号，请直接登录", ErrConflict)
	}
	var dup int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM users WHERE username_key=?`, strings.ToLower(username)).Scan(&dup); err != nil {
		return User{}, err
	}
	if dup > 0 {
		return User{}, fmt.Errorf("%w: 用户名已存在", ErrConflict)
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return User{}, err
	}
	u := User{ID: newID(), Username: username, PasswordHash: string(hash), CreatedAt: now()}
	if _, err := s.db.Exec(`INSERT INTO users(id,username,username_key,password_hash,created_at) VALUES(?,?,?,?,?)`,
		u.ID, u.Username, strings.ToLower(u.Username), u.PasswordHash, u.CreatedAt); err != nil {
		return User{}, err
	}
	return u, nil
}

// VerifyUser 校验用户名密码；失败返回通用错误，避免枚举账号。
func (s *Store) VerifyUser(username, password string) (User, error) {
	username = strings.TrimSpace(username)
	var u User
	err := s.db.QueryRow(`SELECT id,username,password_hash,created_at FROM users WHERE username_key=?`, strings.ToLower(username)).
		Scan(&u.ID, &u.Username, &u.PasswordHash, &u.CreatedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return User{}, fmt.Errorf("用户名或密码错误")
		}
		return User{}, err
	}
	if bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), []byte(password)) != nil {
		return User{}, fmt.Errorf("用户名或密码错误")
	}
	return u, nil
}

// ---------- 会话（持久化，重启不掉登录） ----------

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// CreateSession 记录会话。仅存令牌哈希，数据库泄露也无法冒用。
func (s *Store) CreateSession(token, username string, expiresAt time.Time) error {
	_, err := s.db.Exec(`INSERT INTO sessions(token_hash,username,created_at,expires_at) VALUES(?,?,?,?)`,
		hashToken(token), username, now(), expiresAt.Unix())
	return err
}

// SessionUser 查会话对应的用户名，过期视为无效。
func (s *Store) SessionUser(token string) (string, bool) {
	if token == "" {
		return "", false
	}
	var name string
	err := s.db.QueryRow(`SELECT username FROM sessions WHERE token_hash=? AND expires_at>?`, hashToken(token), time.Now().Unix()).Scan(&name)
	if err != nil {
		return "", false
	}
	return name, true
}

func (s *Store) DeleteSession(token string) {
	_, _ = s.db.Exec(`DELETE FROM sessions WHERE token_hash=?`, hashToken(token))
}

// CleanupSessions 清理过期会话。
func (s *Store) CleanupSessions() error {
	_, err := s.db.Exec(`DELETE FROM sessions WHERE expires_at<=?`, time.Now().Unix())
	return err
}

// Stats 返回主页仪表盘统计数据。
func (s *Store) Stats() map[string]int {
	var items, locations, withImage int
	_ = s.db.QueryRow(`SELECT COUNT(*), COUNT(*) FILTER (WHERE image_file<>'') FROM items`).Scan(&items, &withImage)
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM locations`).Scan(&locations)
	return map[string]int{
		"items":     items,
		"locations": locations,
		"withImage": withImage,
	}
}
