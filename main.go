package main

import (
	"bufio"
	"crypto/rand"
	"embed"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	"image/jpeg"
	_ "image/png"
	"io"
	"io/fs"
	"log"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	qrcode "github.com/skip2/go-qrcode"
	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
)

//go:embed web
var webFS embed.FS

// Version 是系统版本号，打包镜像与页面展示均以此为准。
const Version = "1.0.5"

const maxUploadBytes = 10 << 20 // 10 MB
const thumbMaxSide = 480       // 缩略图最长边

var allowedImageExt = map[string]string{
	"image/jpeg": ".jpg",
	"image/jpg":  ".jpg",
	"image/png":  ".png",
	"image/webp": ".webp",
	"image/gif":  ".gif",
}

// 会话通过 HttpOnly Cookie 传递，登录态存数据库，重启容器不掉线。
const (
	sessionCookie = "fi_session"
	sessionTTL    = 30 * 24 * time.Hour
)

type server struct {
	store *Store
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func decodeJSON(r *http.Request, v any) error {
	defer r.Body.Close()
	dec := json.NewDecoder(r.Body)
	return dec.Decode(v)
}

func (s *server) health(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "time": now(), "version": Version})
}

// version 返回系统版本号（无需登录，供登录页与主页展示）。
func (s *server) version(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"version": Version})
}

// ---------- 账号 / 会话 ----------

func isHTTPS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	return strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

func (s *server) setSessionCookie(w http.ResponseWriter, r *http.Request, token string) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   isHTTPS(r),
		MaxAge:   int(sessionTTL.Seconds()),
	})
}

func (s *server) clearSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
	})
}

// createSession 生成随机令牌并写入数据库，同时下发 HttpOnly Cookie。
func (s *server) createSession(w http.ResponseWriter, r *http.Request, username string) (string, error) {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	token := hex.EncodeToString(b)
	if err := s.store.CreateSession(token, username, time.Now().Add(sessionTTL)); err != nil {
		return "", err
	}
	s.setSessionCookie(w, r, token)
	return token, nil
}

// tokenFromRequest 优先读 HttpOnly Cookie，兼容 Authorization: Bearer（命令行/脚本调用）。
func tokenFromRequest(r *http.Request) string {
	if c, err := r.Cookie(sessionCookie); err == nil && c.Value != "" {
		return c.Value
	}
	auth := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if strings.HasPrefix(auth, prefix) {
		return strings.TrimSpace(auth[len(prefix):])
	}
	return ""
}

// sessionUser 解析当前登录用户；会话存于数据库，服务重启后依然有效。
func (s *server) sessionUser(r *http.Request) (string, bool) {
	return s.store.SessionUser(tokenFromRequest(r))
}

// authStatus 返回是否已有账号、当前是否已登录。无需鉴权。
func (s *server) authStatus(w http.ResponseWriter, r *http.Request) {
	name, ok := s.sessionUser(r)
	writeJSON(w, http.StatusOK, map[string]any{
		"registered":    s.store.UserCount() > 0,
		"authenticated": ok,
		"username":      name,
	})
}

// authRegister 首次使用注册账号；系统已有账号时拒绝。
func (s *server) authRegister(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Username string `json:"username"`
		Password string `json:"password"`
		Confirm  string `json:"confirm"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求体不是合法 JSON"})
		return
	}
	if body.Password != body.Confirm {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "两次输入的密码不一致"})
		return
	}
	u, err := s.store.RegisterUser(body.Username, body.Password)
	if err != nil {
		if errors.Is(err, ErrConflict) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	token, sessErr := s.createSession(w, r, u.Username)
	if sessErr != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "会话创建失败"})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"token": token, "username": u.Username})
}

// authLogin 校验账号密码并签发会话 token。
func (s *server) authLogin(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求体不是合法 JSON"})
		return
	}
	u, err := s.store.VerifyUser(body.Username, body.Password)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": err.Error()})
		return
	}
	token, sessErr := s.createSession(w, r, u.Username)
	if sessErr != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "会话创建失败"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"token": token, "username": u.Username})
}

// authLogout 注销当前会话并清除 Cookie；令牌缺失也返回成功。
func (s *server) authLogout(w http.ResponseWriter, r *http.Request) {
	if token := tokenFromRequest(r); token != "" {
		s.store.DeleteSession(token)
	}
	s.clearSessionCookie(w)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// isPublic 判断无需登录即可访问的路径：健康检查、鉴权接口、静态页面与上传图片。
func (s *server) isPublic(r *http.Request) bool {
	p := r.URL.Path
	if p == "/api/health" || p == "/api/version" {
		return true
	}
	if strings.HasPrefix(p, "/api/auth/") {
		return true
	}
	// 二维码 PNG 由 <img> 标签直接加载，无法携带请求头，保持公开（仅把文本编码为二维码）。
	if p == "/api/qr" {
		return true
	}
	if !strings.HasPrefix(p, "/api/") {
		return true
	}
	return false
}

// authMiddleware 保护需要登录的 API；未登录返回 401。
func (s *server) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.isPublic(r) {
			next.ServeHTTP(w, r)
			return
		}
		if _, ok := s.sessionUser(r); ok {
			next.ServeHTTP(w, r)
			return
		}
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "未登录或登录已过期"})
	})
}

func (s *server) stats(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.store.Stats())
}

func (s *server) summary(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.store.Summary())
}

// renameTag 重命名标签：同步更新到所有使用该标签的物品。
func (s *server) renameTag(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Old string `json:"old"`
		New string `json:"new"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求体不是合法 JSON"})
		return
	}
	err := s.store.RenameTag(body.Old, body.New)
	switch {
	case errors.Is(err, ErrNotFound):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "标签不存在"})
	case err != nil:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
	default:
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "tags": s.store.AllTags()})
	}
}

// createTag 新增标签（可与物品尚未关联，方便先建后用）。
func (s *server) createTag(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name string `json:"name"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求体不是合法 JSON"})
		return
	}
	err := s.store.CreateTag(body.Name)
	switch {
	case errors.Is(err, ErrConflict):
		writeJSON(w, http.StatusConflict, map[string]string{"error": "标签已存在"})
	case err != nil:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
	default:
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "tags": s.store.AllTags()})
	}
}

// deleteTag 删除标签：从所有物品上移除该标签。
func (s *server) deleteTag(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	items, err := s.store.DeleteTag(name)
	switch {
	case errors.Is(err, ErrNotFound):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "标签不存在"})
	case err != nil:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
	default:
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "items": items, "tags": s.store.AllTags()})
	}
}

// ---------- 位置 ----------

func (s *server) listLocations(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.store.ListLocations())
}

func (s *server) createLocation(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name     string `json:"name"`
		ParentID string `json:"parentId"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求体不是合法 JSON"})
		return
	}
	loc, err := s.store.AddLocation(body.Name, body.ParentID, "")
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusCreated, loc)
}

// renameLocation 重命名位置：返回新位置对象，并把该位置子树下物品的
// 显示名与检索路径一并刷新（items 为受影响的物品数量）。
func (s *server) renameLocation(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		Name string `json:"name"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求体不是合法 JSON"})
		return
	}
	loc, affected, err := s.store.RenameLocation(id, body.Name)
	switch {
	case errors.Is(err, ErrNotFound):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "位置不存在"})
	case errors.Is(err, ErrConflict):
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
	case err != nil:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
	default:
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "location": loc, "items": affected})
	}
}

// uploadLocationImage 上传或替换某位置的布局图片。
func (s *server) uploadLocationImage(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	prev, ok := s.store.LocationByID(id)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "位置不存在"})
		return
	}
	newImage, _, thumb, err := s.saveImage(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	keepImage := newImage == ""
	updated, err := s.store.UpdateLocationImage(id, newImage, thumb, keepImage)
	if err != nil {
		s.removeImage(newImage, thumb)
		if errors.Is(err, ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "位置不存在"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if !keepImage && prev.ImageFile != "" && prev.ImageFile != newImage {
		s.removeImage(prev.ImageFile, prev.ThumbFile)
	}
	writeJSON(w, http.StatusOK, updated)
}

func (s *server) deleteLocation(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	old, err := s.store.DeleteLocation(id)
	switch {
	case errors.Is(err, ErrNotFound):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "位置不存在"})
	case errors.Is(err, ErrConflict):
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
	case err != nil:
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
	default:
		s.removeImage(old.ImageFile, old.ThumbFile)
		writeJSON(w, http.StatusOK, map[string]any{"deleted": true})
	}
}

// ---------- 物品 ----------

func (s *server) listItems(w http.ResponseWriter, r *http.Request) {
	locParam := r.URL.Query().Get("location")
	f := ItemFilter{Tag: r.URL.Query().Get("tag"), Query: r.URL.Query().Get("q")}
	if locParam != "" {
		if _, ok := s.store.LocationByID(locParam); ok {
			f.LocationID = locParam
		} else {
			f.LocationName = locParam
		}
	}
	writeJSON(w, http.StatusOK, s.store.ListItems(f))
}

func (s *server) listTags(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.store.AllTags())
}

func (s *server) getItem(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	it, err := s.store.GetItem(id)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "物品不存在"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, it)
}

// qrCode 根据文本生成二维码 PNG。
func (s *server) qrCode(w http.ResponseWriter, r *http.Request) {
	text := strings.TrimSpace(r.URL.Query().Get("text"))
	if text == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "缺少二维码内容"})
		return
	}
	if len(text) > 500 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "二维码内容过长"})
		return
	}
	png, err := qrcode.Encode(text, qrcode.Medium, 256)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "二维码生成失败"})
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	_, _ = w.Write(png)
}

// saveImage 保存原图并同步生成缩略图；未上传图片时全部返回空。
// 返回（原图文件名, 原始文件名, 缩略图文件名, 错误）。
func (s *server) saveImage(r *http.Request) (string, string, string, error) {
	file, header, err := r.FormFile("image")
	if err != nil {
		// 没有上传图片是允许的
		return "", "", "", nil
	}
	defer file.Close()

	ctype := header.Header.Get("Content-Type")
	ext, ok := allowedImageExt[ctype]
	if !ok {
		// 退回到文件名后缀判断
		ext = strings.ToLower(filepath.Ext(header.Filename))
		switch ext {
		case ".jpg", ".jpeg", ".png", ".webp", ".gif":
			if ext == ".jpeg" {
				ext = ".jpg"
			}
		default:
			return "", "", "", fmt.Errorf("不支持的图片类型：%s", ctype)
		}
	}

	b := make([]byte, 16)
	_, _ = rand.Read(b)
	name := hex.EncodeToString(b) + ext
	thumb := strings.TrimSuffix(name, ext) + ".thumb.jpg"
	dst := filepath.Join(s.store.UploadDir(), name)
	out, err := os.Create(dst)
	if err != nil {
		return "", "", "", err
	}
	if _, err := copyLimited(out, file, maxUploadBytes+1); err != nil {
		out.Close()
		_ = os.Remove(dst)
		return "", "", "", err
	}
	out.Close()

	// 缩略图失败不影响上传主流程（例如超大图解码失败），前端会回落到原图。
	if err := makeThumb(dst, filepath.Join(s.store.ThumbDir(), thumb), thumbMaxSide); err != nil {
		log.Printf("生成缩略图失败（%s）：%v", name, err)
		thumb = ""
	}
	return name, header.Filename, thumb, nil
}

// makeThumb 把图片等比缩到最长边不超过 maxSide，输出 JPEG（体积小、列表加载快）。
func makeThumb(src, dst string, maxSide int) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	img, _, err := image.Decode(in)
	if err != nil {
		return err
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return fmt.Errorf("图片尺寸异常")
	}
	scale := float64(maxSide) / float64(w)
	if h > w {
		scale = float64(maxSide) / float64(h)
	}
	nw, nh := w, h
	if scale < 1 {
		nw = int(math.Round(float64(w) * scale))
		nh = int(math.Round(float64(h) * scale))
		if nw < 1 {
			nw = 1
		}
		if nh < 1 {
			nh = 1
		}
	}
	thumbImg := image.NewRGBA(image.Rect(0, 0, nw, nh))
	draw.CatmullRom.Scale(thumbImg, thumbImg.Bounds(), img, b, draw.Src, nil)

	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()
	return jpeg.Encode(out, thumbImg, &jpeg.Options{Quality: 82})
}

func copyLimited(dst *os.File, src io.Reader, limit int64) (int64, error) {
	buf := make([]byte, 32*1024)
	var total int64
	for {
		n, err := src.Read(buf)
		if n > 0 {
			total += int64(n)
			if total > limit {
				return total, fmt.Errorf("图片大小超过 10MB 限制")
			}
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return total, werr
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return total, nil
			}
			return total, err
		}
	}
}

// removeImage 同时清理原图与缩略图；文件名一律取 basename，杜绝路径穿越。
func (s *server) removeImage(name, thumb string) {
	if name != "" {
		_ = os.Remove(filepath.Join(s.store.UploadDir(), filepath.Base(name)))
	}
	if thumb != "" {
		_ = os.Remove(filepath.Join(s.store.ThumbDir(), filepath.Base(thumb)))
	}
}

func parseItemForm(r *http.Request) (Item, error) {
	if err := r.ParseMultipartForm(maxUploadBytes); err != nil {
		return Item{}, err
	}
	qty, _ := strconv.Atoi(r.FormValue("quantity"))
	return Item{
		Name:         r.FormValue("name"),
		Description:  r.FormValue("description"),
		LocationID:  r.FormValue("locationId"),
		LocationName: r.FormValue("locationName"),
		Barcode:     r.FormValue("barcode"),
		Tags:        normalizeTags(r.FormValue("tags")),
		Quantity:    qty,
	}, nil
}

func (s *server) createItem(w http.ResponseWriter, r *http.Request) {
	in, err := parseItemForm(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	imageFile, _, thumbFile, err := s.saveImage(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	item, err := s.store.AddItem(in, imageFile, thumbFile)
	if err != nil {
		s.removeImage(imageFile, thumbFile)
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusCreated, item)
}

// csvColumnAliases 把中英文表头列名映射到标准字段。
var csvColumnAliases = map[string]string{
	"名称": "name", "物品名称": "name", "name": "name", "title": "name",
	"位置": "location", "所在位置": "location", "位置路径": "location", "location": "location",
	"标签": "tags", "tag": "tags", "tags": "tags",
	"条码": "barcode", "编号": "barcode", "条码/编号": "barcode", "barcode": "barcode",
	"数量": "quantity", "quantity": "quantity", "qty": "quantity",
	"备注": "description", "描述": "description", "备注描述": "description", "description": "description",
}

// importItems 解析 CSV 批量导入物品；返回成功条数、失败条数与逐行错误明细。
func (s *server) importItems(w http.ResponseWriter, r *http.Request) {
	file, _, err := r.FormFile("file")
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "未选择上传的 CSV 文件"})
		return
	}
	defer file.Close()

	reader := csv.NewReader(bufio.NewReader(file))
	reader.LazyQuotes = true
	reader.TrimLeadingSpace = true
	reader.FieldsPerRecord = -1
	records, err := reader.ReadAll()
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "CSV 解析失败：" + err.Error()})
		return
	}
	if len(records) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "文件内容为空"})
		return
	}

	// 解析表头；识别不到「名称」列时按固定顺序：名称,位置,标签,条码,数量,备注
	colIdx := map[string]int{}
	for i, h := range records[0] {
		clean := strings.TrimPrefix(strings.TrimSpace(h), "\ufeff")
		key := csvColumnAliases[clean]
		if key == "" {
			key = csvColumnAliases[strings.ToLower(clean)]
		}
		if key != "" {
			colIdx[key] = i
		}
	}
	startRow := 1
	if _, ok := colIdx["name"]; !ok {
		colIdx = map[string]int{"name": 0, "location": 1, "tags": 2, "barcode": 3, "quantity": 4, "description": 5}
		startRow = 0
	}

	getField := func(row []string, key string) string {
		i, ok := colIdx[key]
		if !ok || i >= len(row) {
			return ""
		}
		return strings.TrimSpace(row[i])
	}

	added, failed := 0, 0
	errs := []map[string]any{}
	for ri, row := range records[startRow:] {
		rowNo := startRow + ri + 1
		name := getField(row, "name")
		if name == "" {
			continue // 跳过空行
		}
		qty, _ := strconv.Atoi(getField(row, "quantity"))
		in := Item{
			Name:         name,
			LocationName: getField(row, "location"),
			Barcode:      getField(row, "barcode"),
			Description:  getField(row, "description"),
			Quantity:     qty,
			Tags:         normalizeTags(getField(row, "tags")),
		}
		if _, err := s.store.AddItem(in, "", ""); err != nil {
			failed++
			errs = append(errs, map[string]any{"row": rowNo, "name": name, "reason": err.Error()})
			continue
		}
		added++
	}

	writeJSON(w, http.StatusOK, map[string]any{"added": added, "failed": failed, "errors": errs})
}

func (s *server) updateItem(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	in, err := parseItemForm(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	// 记录更新前的图片，便于替换后清理
	prev, _ := s.store.GetItem(id)
	newImage, _, thumbImage, err := s.saveImage(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	keepImage := newImage == ""
	updated, err := s.store.UpdateItem(id, in, newImage, thumbImage, keepImage)
	if err != nil {
		s.removeImage(newImage, thumbImage)
		if errors.Is(err, ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "物品不存在"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	// 替换图片后清理旧图
	if !keepImage && prev.ImageFile != "" && prev.ImageFile != newImage {
		s.removeImage(prev.ImageFile, prev.ThumbFile)
	}
	writeJSON(w, http.StatusOK, updated)
}

func (s *server) deleteItem(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	old, err := s.store.DeleteItem(id)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "物品不存在"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	s.removeImage(old.ImageFile, old.ThumbFile)
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true})
}

// batchEditItems 批量修改所选物品的位置与标签。
func (s *server) batchEditItems(w http.ResponseWriter, r *http.Request) {
	var body struct {
		IDs          []string `json:"ids"`
		MoveLocation bool     `json:"moveLocation"`
		LocationID   string   `json:"locationId"`
		LocationName string   `json:"locationName"`
		TagsMode     string   `json:"tagsMode"`
		Tags         []string `json:"tags"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求体不是合法 JSON"})
		return
	}
	n, err := s.store.BatchEditItems(body.IDs, BatchEdit{
		MoveLocation: body.MoveLocation,
		LocationID:   body.LocationID,
		LocationName: body.LocationName,
		TagsMode:     body.TagsMode,
		Tags:         body.Tags,
	})
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "items": n})
}

func (s *server) serveUpload(w http.ResponseWriter, r *http.Request) {
	name := filepath.Base(r.PathValue("file"))
	if name == "" || name == "." {
		http.NotFound(w, r)
		return
	}
	http.ServeFile(w, r, filepath.Join(s.store.UploadDir(), name))
}

// serveThumb 输出缩略图；地址中不含目录层级，只允许上传目录下的文件名。
func (s *server) serveThumb(w http.ResponseWriter, r *http.Request) {
	name := filepath.Base(r.PathValue("file"))
	if name == "" || name == "." {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "public, max-age=604800")
	http.ServeFile(w, r, filepath.Join(s.store.ThumbDir(), name))
}

func main() {
	dataDir := os.Getenv("INV_DATA")
	if dataDir == "" {
		dataDir = "/data"
	}
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	store, err := NewStore(dataDir)
	if err != nil {
		log.Fatalf("初始化存储失败：%v", err)
	}
	defer store.Close()
	s := &server{store: store}

	// 每小时清理过期会话，避免表无限增长。
	go func() {
		t := time.NewTicker(time.Hour)
		defer t.Stop()
		for range t.C {
			if err := store.CleanupSessions(); err != nil {
				log.Printf("清理过期会话失败：%v", err)
			}
		}
	}()

	sub, _ := fs.Sub(webFS, "web")
	fileServer := http.FileServer(http.FS(sub))

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/health", s.health)
	mux.HandleFunc("GET /api/version", s.version)
	mux.HandleFunc("GET /api/auth/status", s.authStatus)
	mux.HandleFunc("POST /api/auth/register", s.authRegister)
	mux.HandleFunc("POST /api/auth/login", s.authLogin)
	mux.HandleFunc("POST /api/auth/logout", s.authLogout)
	mux.HandleFunc("GET /api/stats", s.stats)
	mux.HandleFunc("GET /api/summary", s.summary)
	mux.HandleFunc("PUT /api/tags/rename", s.renameTag)
	mux.HandleFunc("POST /api/tags", s.createTag)
	mux.HandleFunc("DELETE /api/tags/{name}", s.deleteTag)
	mux.HandleFunc("GET /api/locations", s.listLocations)
	mux.HandleFunc("POST /api/locations", s.createLocation)
	mux.HandleFunc("PUT /api/locations/{id}/rename", s.renameLocation)
	mux.HandleFunc("POST /api/locations/{id}/image", s.uploadLocationImage)
	mux.HandleFunc("DELETE /api/locations/{id}", s.deleteLocation)
	mux.HandleFunc("GET /api/tags", s.listTags)
	mux.HandleFunc("GET /api/items", s.listItems)
	mux.HandleFunc("GET /api/items/{id}", s.getItem)
	mux.HandleFunc("POST /api/items", s.createItem)
	mux.HandleFunc("POST /api/items/batch", s.batchEditItems)
	mux.HandleFunc("POST /api/items/import", s.importItems)
	mux.HandleFunc("PUT /api/items/{id}", s.updateItem)
	mux.HandleFunc("DELETE /api/items/{id}", s.deleteItem)
	mux.HandleFunc("GET /api/qr", s.qrCode)
	// 图片文件由 <img> 标签直接引用，无法携带请求头，保持开放（文件名为随机十六进制）。
	mux.HandleFunc("GET /uploads/{file}", s.serveUpload)
	mux.HandleFunc("GET /uploads/thumbs/{file}", s.serveThumb)
	mux.Handle("GET /", fileServer)

	srv := &http.Server{
		Addr:         ":" + port,
		Handler:      logging(recoverer(s.authMiddleware(mux))),
		ReadTimeout:  30 * time.Second,
		WriteTimeout: 30 * time.Second,
	}

	log.Printf("家庭物资管理 %s 已启动，监听 :%s，数据目录 %s（SQLite：%s）", Version, port, dataDir, store.DatabasePath())
	if err := srv.ListenAndServe(); err != nil {
		log.Fatal(err)
	}
}

func logging(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		next.ServeHTTP(w, r)
		log.Printf("%s %s (%s)", r.Method, r.URL.Path, time.Since(start))
	})
}

func recoverer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				log.Printf("panic: %v", rec)
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "服务器内部错误"})
			}
		}()
		next.ServeHTTP(w, r)
	})
}
