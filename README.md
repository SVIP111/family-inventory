# 家庭物资管理（family-inventory）

一个自托管的家庭物品 / 位置台账工具：Go 静态后端 + 内嵌原生 HTML/JS 前端，单容器部署，数据以 SQLite 单文件数据库 + 图片文件持久化，适合家庭内网使用。

**当前版本：v1.0.5**（用户菜单「关于」弹窗内查看版本号）。

## 功能特性

- **账号登录 / 首次注册**：首次打开注册管理员账号，之后登录使用；密码 bcrypt 哈希存储，数据接口需登录后访问。
- **登录态持久化**：会话写入数据库（仅存令牌哈希）并以 HttpOnly Cookie 下发，容器重启、浏览器关闭都不会掉登录，有效期 30 天。
- **层级位置树**：位置支持多级父子结构（如 `主卧 → 主卧衣柜 → 第一层`），按父位置筛选自动包含全部后代位置。位置可随时重命名（`PUT /api/locations/{id}/rename`）：已存放在该位置（含全部子位置）的物品显示名、完整路径、搜索索引会一并更新，旧名立即失效、新名立即可筛。位置树每行只常驻「＋子位置」，布局图 / 二维码 / 重命名 / 删除收进「更多 ▾」菜单。
- **物品台账**：名称、位置、数量、条码 / 编号、标签、备注、配图；网格 / 列表两种视图；关键字搜索命中名称、备注、位置完整路径、条码与标签。
- **缩略图**：上传图片时自动生成最长边 480px 的 JPEG 缩略图，列表与位置树只加载缩略图，详情弹窗才加载原图，弱网 / 手机访问明显更快。
- **物品详情**：点击卡片 / 行弹出详情窗，展示图片、位置路径、数量、条码、标签、备注与时间，可跳转编辑或查看二维码。
- **标签管理**：在用户菜单中打开标签列表（含各标签件数与「未使用」标记），支持新增、重命名、删除。新增的标签会保留在列表与录入表单的快捷选项里；重命名会同步更新到所有使用该标签的物品，与既有标签同名时自动合并去重；删除会从所有物品上摘掉该标签（物品本身不受影响）。新增 / 编辑物品时可点击既有标签快速选中，也可输入新标签。
- **仪表盘**：独立汇总页面，含按位置、按标签两组环形饼图，以及各位置件数、物品数量 Top 10 两组横向柱状图；图例 / 柱条点击返回列表，仅按该维度筛选，同时清除另一维度条件与关键字搜索词（不与既有条件组合），再次点击同一项可取消该维度。
- **批量导入**：上传 UTF-8 CSV（名称、位置、标签、条码、数量、备注），位置路径不存在时自动逐级创建；返回成功 / 失败明细。
- **批量操作**：选择模式下勾选多个物品，可一次性**修改位置**（挪到同一位置，填完整路径不存在会自动创建）、**修改标签**（添加 / 移除 / 替换为 / 清空，可点选既有标签或直接输入）、**导出所选二维码**、**删除所选**。
- **二维码标签**：物品 / 位置均可生成专属二维码；可批量排版打印标签页（浏览器打印或另存 PDF），也可单独下载 PNG。
- **位置布局图**：每个位置可上传平面 / 布局照片，主页按位置筛选后可查看。
- **扫码录入 / 扫码搜索**：调用浏览器原生 BarcodeDetector 识别条码 / 二维码（摄像头需 HTTPS 或 localhost 环境）。
- **导航组织**：位置管理、批量导入、批量管理、标签管理、关于（查看版本号）、退出登录收进右上角用户菜单；顶栏保留「物品列表」返回入口与「仪表盘」入口，随时可切回列表。

## 技术栈

- 后端：Go 1.22，标准库 `net/http`，`golang.org/x/crypto/bcrypt` 密码哈希，`skip2/go-qrcode` 生成二维码。
- 数据库：`modernc.org/sqlite`（纯 Go 实现的 SQLite，**无需 CGO**，仍可静态交叉编译），单文件 `inventory.db`，事务 + WAL 保证一致性。
- 图片处理：`golang.org/x/image`（缩放缩略图、支持 WebP 解码）+ 标准库 `image/jpeg`。
- 前端：原生 HTML / CSS / JavaScript，无构建步骤、无外部 JS 依赖，编译时内嵌进二进制。
- 存储：`/data/inventory.db`（账号、位置、物品、会话）+ `/data/uploads/`（原图）+ `/data/uploads/thumbs/`（缩略图）。

## 目录结构

```
family-inventory/
├── main.go                      # HTTP 路由、接口处理器、鉴权中间件、图片 / 二维码 / 缩略图
├── store.go                     # SQLite 存储层：表结构、旧 JSON 迁移、位置树与业务查询
├── go.mod / go.sum
├── web/                         # 内嵌前端：index.html / app.js / style.css
├── Dockerfile                   # 多阶段构建，支持 amd64 / arm64
├── docker-compose.yml           # NAS / Docker 编排示例
├── .github/workflows/build-image.yml  # 推 tag 自动构建多架构镜像并推 GHCR
└── docs/部署说明.md              # 威联通 NAS 导入与部署说明（含校验和）
```

## 数据存储与升级迁移

- 新数据全部写入 `/data/inventory.db`（SQLite）。备份时连同 `/data/uploads/` 一起打包即可。
- **从 v1.0.1 升级**：直接替换镜像 / 二进制后启动，程序发现旧的 `/data/data.json` 会自动一次性导入数据库，并把原文件改名为 `data.json.legacy` 留档；账号、位置、物品、标签、配图路径全部保留，无需手工操作。
- 数据库已存在数据时不会重复导入，重复启动是安全的。

## 本地构建与运行

```bash
# 编译静态二进制（CGO 关闭；SQLite 为纯 Go 实现，无需 gcc）
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w" -o inventory .

# 运行（数据目录与端口可用环境变量覆盖）
INV_DATA=./data PORT=8080 ./inventory
```

浏览器访问 `http://localhost:8080`，首次打开先注册账号。

## Docker 部署

镜像入口 `/app/inventory`，暴露 `8080`，数据卷 `/data`。

### 方式一：直接拉取 GHCR 多架构镜像（推荐，免本地构建）

推送 `v*` 标签后 GitHub Actions 会自动构建 `linux/amd64` 与 `linux/arm64` 两套镜像：

```bash
docker pull ghcr.io/svip111/family-inventory:1.0.5
docker run -d --name family-inventory --restart unless-stopped \
  -p 8080:8080 -v /share/Container/family-inventory/data:/data \
  ghcr.io/svip111/family-inventory:1.0.5
```

> 国内网络拉 `ghcr.io` 若缓慢，可在 NAS 上配置镜像加速，或改用下方离线镜像包导入。

### 方式二：本地导入离线镜像包

```bash
docker load -i family-inventory-1.0.5-amd64.tar
docker run -d \
  --name family-inventory \
  --restart unless-stopped \
  -p 8080:8080 \
  -v /share/Container/family-inventory/data:/data \
  family-inventory:1.0.5
```

或使用随附的 `docker-compose.yml`：

```bash
docker compose up -d
```

### 方式三：自行构建多架构镜像

```bash
docker buildx build --platform linux/amd64,linux/arm64 -t family-inventory:1.0.5 --load .
```

详细的 NAS 导入步骤、校验和与注意事项见 [`docs/部署说明.md`](docs/部署说明.md)。

## 环境变量

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `INV_DATA` | `/data` | 数据与图片存储目录（含 `inventory.db` 与 `uploads/`） |
| `PORT` | `8080` | 容器内监听端口 |

## 安全说明

- 单账号设计：首个注册账号即管理员，之后不再开放注册。
- 会话以随机令牌存数据库（数据库内只保存 SHA-256 哈希），通过 `HttpOnly` + `SameSite=Lax` Cookie 传递，默认 30 天有效；退出登录会删除服务端记录。经 HTTPS 反向代理访问时自动附加 `Secure` 标记（识别 `X-Forwarded-Proto`）。
- 定位为家庭内网工具；如需外网访问，请通过反向代理叠加 HTTPS 与访问控制，不要直接暴露到公网。
- 二维码图片与上传图片由浏览器直接加载，对应接口未做登录校验；数据读写接口均需登录。

## 许可

本项目基于 [MIT License](LICENSE) 开源，可自由使用、修改与再分发，需保留版权与许可声明。
