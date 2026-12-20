# picapi

随机图片 API + 简洁图片站，Go 单二进制，纯标准库，前端内嵌。作者：Alilang。

## 功能

- 随机出图：按设备自动选横竖屏，或指定横屏 / 竖屏
- 文件夹就是标签：按任意层级文件夹标签、顶层分类（兼容）、方向筛选随机图，支持包含 / 排除多值
- 文件夹图集分页、随机文件夹图集、标签预览、热门/精选标签
- 首页统计与随机预览、接口文档、用法示例、FAQ、反馈
- 全部标签页：搜索、字母索引、点标签预览
- 定时重扫图片目录，新图自动收录；单 IP 限流
- 图片源可二选一或并存：本地目录，或通过 OpenList 读取云盘文件（也可两者合并）
- 管理后端 `/admin`：首次部署注册管理员账号，在页面里指定本地图片路径与云盘挂载路径，保存即重扫生效
- AI 自动识别打标签（可选）：接 OpenAI 兼容接口或 Anthropic Claude，后台逐张识别，标签与文件夹标签合并

## 图片目录结构

文件夹就是标签，递归扫描 `webp / jpg / jpeg / png / gif / avif`。图片路径上
每一级文件夹名都是它的标签（重名去重）；每个文件夹同时是一个图集，包含直属
和全部子级图片。`categories` 接口为兼容保留，只返回顶层文件夹作为分类；
根目录图片无标签，归入「默认」分类和默认图集。

```text
photos/
└── 风景/              ← 标签「风景」，也是图集「风景」
    └── 山水集/        ← 标签「山水集」，也是图集「风景/山水集」
        ├── 山/        ← 标签「山」，也是图集「风景/山水集/山」
        │   └── a.jpg  ← tags = [风景, 山水集, 山]
        └── 水/
            └── b.jpg  ← tags = [风景, 山水集, 水]
└── root.jpg           ← tags = []，默认分类 / 默认图集
```

## 部署

六种方式任选其一。部署只需最简配置：端口默认 `8899`，本地图片目录只读挂载、数据目录持久化。OpenList 云盘、AI 识别等都在部署后首次注册管理员账号，再在后台设置页配置，部署文件里不用预填。**首次部署打开首页（`http://服务器IP:8899/`）顶部会提示「首次部署：请先注册管理员账号」**，点横幅按钮跳注册页；注册完成后横幅自动消失。部署后验证：

```bash
curl -I http://localhost:8899/random        # 返回 200 即正常（云盘图默认代理流式出图）
curl "http://localhost:8899/api/site-config"  # 查看统计；needs_setup=true 表示尚未注册管理员
```

### 方式一：Docker Compose 拉镜像（推荐）

前置条件：已装 Docker 与 Compose 插件。无需 clone 源码，新建目录放 `docker-compose.yml` 即可。

最简 compose：

```yaml
services:
  picapi:
    image: ghcr.io/gugetang/picapi:latest
    container_name: picapi
    restart: unless-stopped
    ports:
      - "8899:8899"
    volumes:
      - ./picapi:/picapi:ro   # 本地图片目录，只读挂载
      - ./data:/data          # 设置、反馈与缓存
```

```bash
mkdir -p picapi data
docker compose up -d
docker compose logs -f picapi   # 看索引日志
# 更新：docker compose pull && docker compose up -d
```

启动后打开首页 `http://服务器IP:8899/`，顶部横幅会提示首次注册管理员账号（也可直接打开 `/admin`，未注册时自动跳注册页）。OpenList 云盘（地址、Token、云盘路径）、AI 识别、本地图片路径等都在后台设置页配置，保存即生效；本地与云盘可并存合并索引。

`data` 目录权限：宿主机 `./data` 常为 root 所有，容器以 root 启动时会自动把挂载的 `/data` 属主改为容器内 `app`（uid 10001）再降权运行，无需手动处理。若用旧镜像注册时报 `permission denied` 写 `/data/admin.json`，在宿主机执行 `chown -R 10001:10001 ./data` 后重启容器，或更新到新镜像。

### 方式二：Docker 本地构建

前置条件：已装 Docker 与 Compose 插件。适合改过源码或拉不到镜像时。

```bash
git clone https://github.com/gugetang/picapi.git
cd picapi
mkdir -p picapi data
# 把图片放进 picapi/；OpenList 云盘等在启动后 /admin 后台设置
docker compose up -d --build
```

仓库自带 `docker-compose.yml` 为最简版（镜像、端口、picapi 只读挂载、data）；OpenList、AI 等在 `/admin` 后台设置。更新：`git pull && docker compose up -d --build`。

### 方式三：二进制直接运行

前置条件：Go 1.23+ 自行编译，或从 GitHub Releases 下载对应平台二进制（amd64 / arm64）。

```bash
git clone https://github.com/gugetang/picapi.git
cd picapi
go build -o picapi .

# 本地图库
PIC_DIR=./photos PORT=8899 ./picapi

# OpenList 云盘等在启动后打开 /admin 首次注册，再在后台设置

# 后台运行
nohup env PIC_DIR=./photos PORT=8899 AUTO_CROP=1 ./picapi > picapi.log 2>&1 &
```

前端已内嵌二进制，无需额外静态文件；`DATA_DIR` 默认 `./data` 自动创建。

### 方式四：systemd 服务（开机自启）

前置条件：Linux + systemd，二进制已按方式三编译好。把二进制放到 `/opt/picapi/picapi`，图片放 `/opt/picapi/photos`（OpenList 云盘等在后台设置）：

```ini
# /etc/systemd/system/picapi.service
[Unit]
Description=picapi
After=network-online.target
Wants=network-online.target

[Service]
WorkingDirectory=/opt/picapi
ExecStart=/opt/picapi/picapi
Environment=PORT=8899
Environment=PIC_DIR=/opt/picapi/photos
Environment=DATA_DIR=/opt/picapi/data
Environment=AUTO_CROP=0
Restart=on-failure
RestartSec=5
# 建议用普通用户运行：User=picapi

[Install]
WantedBy=multi-user.target
```

```bash
sudo systemctl daemon-reload
sudo systemctl enable --now picapi
systemctl status picapi
journalctl -u picapi -f
```

### 方式五：1Panel 面板部署

前置条件：已装 1Panel。步骤：

1. 容器 → 编排 → 创建编排，名称填 `picapi`。
2. 把方式一的最简 compose 内容粘贴进去：`./picapi` 改为服务器上图片目录的绝对路径（如 `/opt/picapi/picapi:/picapi:ro`），`./data` 同理改绝对路径。启动后打开 `/admin` 首次注册，OpenList 云盘等在后台设置。
3. 端口 `8899` 如需外网直连，在云厂商安全组与 1Panel 防火墙放行；绑域名走反代则不用放行。
4. 保存并启动，在编排列表看日志确认索引完成，再按文首命令验证。
5. 更新镜像：编排里执行拉取镜像后重建，或终端 `docker compose pull && docker compose up -d`。

### 方式六：反向代理绑定域名（HTTPS）

前置条件：域名已解析到服务器，picapi 已用任一方式在本机 `8899` 端口运行。反代后接口地址即 `https://你的域名/random`、`/api/beauty` 等。

Nginx：

```nginx
server {
    listen 80;
    server_name pic.example.com;

    location / {
        proxy_pass http://127.0.0.1:8899;
        proxy_set_header Host $host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;
    }
}
```

HTTPS 用 certbot 一键签发并改配置：`sudo certbot --nginx -d pic.example.com`。

Caddy（自动 HTTPS，域名解析生效即可）：

```caddyfile
pic.example.com {
    reverse_proxy 127.0.0.1:8899
}
```

说明：云盘图默认由 picapi 代理流式出图（部分云盘 CDN 直链有防盗链，浏览器跟随 302 会 403），图片流量经反代返回；后台开启「云盘直链跳转」或单图加 `?redirect=1` 时才 302 跳云盘直链省带宽，`?proxy=1` 强制代理。限流按来源 IP 统计，反代需透传 `X-Forwarded-For`（上面示例已含，Caddy 默认透传）。


### 环境变量（可选）

以下均为可选预填，部署时不用填；OpenList、AI、站点名、公告、自动裁剪、限流、重扫间隔等都可在 `/admin` 后台设置（UI 设置优先）。

| 变量 | 默认值 | 说明 |
|---|---|---|
| `PORT` | `8899` | 监听端口 |
| `PIC_DIR` | `/picapi` | 可选：本地图片目录（只读即可），也可在后台设置；留空禁用本地源。旧设置 `/photos` 不存在时自动回退 `/picapi` |
| `OPENLIST_URL` | 空 | 可选预填：OpenList 地址；推荐在 `/admin` 后台设置 |
| `OPENLIST_TOKEN` | 空 | 可选预填：OpenList API token；推荐在后台设置 |
| `OPENLIST_DIR` | `/` | 可选预填：云盘图片根目录；推荐在后台设置 |
| `OPENLIST_REDIRECT` | `0` | 可选：云盘直链跳转开关，也可在后台设置；默认关（代理出图防 CDN 防盗链 403），开则 302 跳直链省带宽 |
| `CACHE_ENABLED` | `1` | 可选：云盘图本地磁盘缓存开关，也可在后台设置；默认开，拉过的图存 `DATA_DIR/cache`，之后本地秒出不再回源 |
| `CACHE_MAX_GB` | `10` | 可选：本地缓存容量上限（GB），也可在后台设置；超限按最久未用自动删除 |
| `DATA_DIR` | `./data` | 数据目录（管理员账号、设置、反馈与缓存），需可写；Docker 部署时容器启动自动 chown 给 `app`（10001） |
| `SITE_NAME` | `Alilang 图片 API` | 可选：站点名称，也可在后台设置 |
| `SITE_ANNOUNCEMENT` | 空 | 可选：首页公告，也可在后台设置 |
| `RESCAN_SEC` | `60` | 可选：重扫间隔（秒），也可在后台设置 |
| `RATE_LIMIT` | `100/300` | 可选：单 IP 限流，也可在后台设置 |
| `API_ALIASES` | 空 | 自定义英文后缀别名，逗号分隔 `名称=slug`，如 `美女=girl,夜景=nightview`；覆盖内置别名表 |
| `JPEG_QUALITY` | `85` | 裁剪/缩放后输出 JPEG 的质量（1-100） |
| `AUTO_CROP` | `0` | 可选：按设备自动裁剪开关，也可在后台设置；显式 `crop` 参数优先 |
| `CROP_CACHE_MAX` | `128` | 裁剪/缩放结果内存 LRU 缓存条数，`0` 禁用 |
| `ADMIN_PASSWORD` | 空 | 可选恢复密码：设置后可用它登录 `/admin`（任意用户名）并在设置页重置管理员密码；不设置不影响首次注册 |
| `BROWSE_ROOT` | `/` | 管理后端本地路径浏览的允许根目录，浏览与点选不能超出此目录 |
| `AI_ENABLED` | `0` | 可选预填：AI 识别开关；推荐在 `/admin` 后台设置 |
| `AI_PROVIDER` | `openai` | 可选预填：AI 提供商；推荐在后台设置 |
| `AI_BASE_URL` | 按提供商 | 可选预填：AI 接口地址；推荐在后台设置 |
| `AI_API_KEY` | 空 | 可选预填：AI 接口 Key；推荐在 `/admin` 后台设置 |
| `AI_MODEL` | 按提供商 | 可选预填：AI 模型名；推荐在后台设置 |
| `AI_CONCURRENCY` | `2` | 可选预填：AI 识别并发（1-16）；推荐在后台设置 |
| `AI_DAILY_LIMIT` | `0` | 可选预填：AI 单日调用上限，`0` 不限；推荐在后台设置 |

## 管理后端（/admin）

首次部署后打开首页，顶部横幅提示注册管理员账号，点按钮跳注册页
（直接打开 `/admin` 也会自动跳转注册页）：注册管理员用户名 + 密码
（密码以 PBKDF2 哈希存 `DATA_DIR/admin.json`，权限 0600，不存明文）。
注册完成后横幅消失、注册入口自动关闭，之后访问 `/admin` 只能登录；
再次访问注册接口会返回「已初始化」。首页页脚有「设置」入口。
`/api/site-config` 的 `needs_setup` 字段表示是否尚未注册（`true` 未注册）。

登录后可在页面里设置，保存后立即重新扫描索引生效、无需重启：

- **本地图片路径**：可点「浏览…」在服务器目录中点选（受 `BROWSE_ROOT`
  限制，默认 `/`；Docker 部署时即容器内文件系统，图片目录需先挂载进容器）；
  留空为纯云盘模式。填写的路径会校验存在且为目录。
- **OpenList 云盘**：地址、Token（在 OpenList 后台「设置 → 其他 → 令牌」获取）、云盘图片路径（可点「浏览…」
  按云盘文件夹点选，未保存的地址/凭证也可先浏览再保存）。
- 云盘直链跳转开关（默认关：代理出图；开则 302 跳直链省带宽）、站点名、公告、按设备自动裁剪开关、单 IP 限流、重扫间隔。
- 云盘图本地缓存：开关（默认开）、容量上限 GB（默认 10，超限 LRU 淘汰），
  显示已缓存张数/占用/本次启动命中数，可一键清空。缓存存 `DATA_DIR/cache`，
  云盘图首次代理拉取时流式落盘，之后命中直接本地出图（支持 Range/ETag，
  响应头 `X-Cache: hit/miss`）；裁剪与尺寸探测优先用缓存原图，缓存损坏自动删并回源。
- AI 自动识别：开关、提供商（OpenAI 兼容 / Anthropic Claude）、接口地址、
  API Key（不回显）、模型、并发、单日上限，并显示识别进度。
- 修改管理员密码。

设置持久化到 `DATA_DIR/settings.json`（0600，原子写入），优先级：
**UI 设置 > 环境变量 > 默认值**。Token / OpenList 密码在页面只显示
「已设置」，不回显明文，留空不修改，勾选清除才删除。
忘记管理员密码时，可临时设置环境变量 `ADMIN_PASSWORD` 重启，
用它登录（任意用户名）后在设置页重置密码，再移除该变量。

## 云盘图片源（OpenList）

在 `/admin` 后台设置 OpenList 地址、凭证与云盘路径后，服务通过 OpenList API 递归读取云盘图片目录下的图片，
目录模型与本地相同：相对云盘图片根目录，路径上每一级文件夹名都是标签，每个文件夹也是一个图集。
隐藏文件跳过，密码目录跳过；定时重扫同 `RESCAN_SEC`，API 失败时保留上一轮索引不清空。

本地与云盘可并存合并索引；同名文件夹合并为同一标签并累计数量，文件夹图集按来源隔离（本地与云盘的同路径文件夹是两个图集）。
云盘图片默认由本服务代理流式返回：服务器先抓取签名直链转发（不带浏览器 UA 与 Referer、
不带 gzip 压缩头）；部分云盘（如 115）的直链签名绑定取链 IP，服务器直抓会被
403 invalid signature，此时自动改走 OpenList 的 `/d<路径>?sign=<sign>` 代理下载
（较慢但可通），成功后该文件后续直接走 `/d` 不再先试直链。签名与 sign 带缓存，
过期前自动刷新。后台设置「云盘直链跳转」（默认关）开启后改为 302 跳云盘直链省带宽；
单图可用 `?redirect=1` 临时直链跳转、`?proxy=1` 强制代理（优先于开关）。云盘图片的宽高在索引后由后台探测：
只用 Range 请求取每张图前 64KB 解析图片头（不下载整图，8 并发），结果缓存到
`DATA_DIR/dims-cache.json`（按云盘路径 + 大小 + 修改时间），重启与重扫不重复探测，
只有新图增量探测；探测失败标记后 24 小时内不重试。探测完成前方向为 `unknown`
（`/random` 自适应无匹配时回退任意方向），完成后云盘图正常参与横竖屏筛选，
`/pc`、`/mobile`、`/random` 按设备自适应均可选中，meta 返回真实宽高。

OpenList 在后台设置页配置即可，不需要在部署文件里填写；本地路径留空即为纯云盘模式。Token / 密码只存后台设置（`DATA_DIR/settings.json`，0600），不写入日志、不下发前端。

## AI 自动识别打标签

可选功能，默认关闭。启用后后台逐张把图片（先缩到长边 512 再发，云盘图
代理抓取后同样处理）送视觉模型识别，返回的标签与文件夹标签合并进索引：
`/api/tags`、`/api/beauty` 这类英文后缀、标签筛选都包含 AI 标签，图片
meta 的 `tags` 为合并结果，另有 `ai_tags` 单独列出 AI 标签。也就是说
不用手动建「美女」文件夹，AI 认出的美女图 `/api/beauty` 一样能出。

识别时模型从预置标签表选 1-5 个（与英文后缀别名表对应：美女、风景、
天空、人物、写真、动漫、壁纸、自然、城市、动物、美食、汽车、游戏、
电影、明星、模特、JK、Cosplay、日本、韩国、海洋、山、花、雪、夜景、
街景、建筑、旅行、摄影、插画、二次元、萌宠、猫、狗、女孩、男孩、
情侣、婚纱、汉服、旗袍、泳装、制服、校服、萝莉、御姐、帅哥、肌肉、
健身、运动、音乐、舞蹈、绘画、书法、科技、太空、星空、日落、日出、
森林、沙漠、湖泊、河流、瀑布、岛屿、乡村、古镇、寺庙、教堂、桥梁、
火车、飞机、摩托、咖啡、茶、酒、甜点、水果、蔬菜），还可补充最多
2 个自由标签。结果存 `DATA_DIR/ai-tags.json`（按路径 + 大小 + 修改
时间），重启、重扫不重复识别，只有新图或改过的图才识别；失败最多
重试 3 次（间隔退避）。识别进度（已识别 / 总数 / 待识别 / 失败 /
今日调用）在 `/admin` 设置页和 `/api/site-config` 的 `ai` 字段可见。

两种接法，都在 `/admin` 设置页配置（提供商、接口地址、API Key、模型、并发、单日上限）：

**接法一：OpenAI 兼容接口**（OpenAI 官方及各类兼容网关，后台提供商选 `openai`，地址默认 `https://api.openai.com/v1`，模型默认 `gpt-4o-mini`）


**接法二：Anthropic Claude**（Messages API，后台提供商选 `anthropic`，地址默认 `https://api.anthropic.com`，模型默认 `claude-haiku-4-5`）


成本提示：每张图一次调用，图片已缩到 512 长边，单次输入量很小；
用 `gpt-4o-mini` / `claude-haiku-4-5` 这类小模型，千张图通常只要
几毛到几元（以服务商定价为准）。图库很大时建议先在后台设单日上限
（如每天 500 张）分批识别，避免一次跑出大账单；开关关闭或 Key 未填
时完全不调用。webp 原图直发（标准库无法解码缩放），avif 本地图跳过
并标记，云盘 avif 发直链给模型。

## 接口

全部 GET（反馈为 POST），返回图片流或 JSON。

| 接口 | 说明 |
|---|---|
| `GET /random` | 随机图片，按 UA 自动横竖屏 |
| `GET /api/pc` / `GET /api/mobile` | 随机横屏 / 竖屏 |
| `GET /api/random` | 同 `/random` |
| `GET /api/random` | 兼容别名 |
| `GET /api/{slug}` | 英文后缀随机图，如 `/api/beauty`（美女）、`/api/scenery`（风景）、`/api/sky`（天空）；内置常用文件夹标签中英别名表（见下），文件夹名本身是英文时直接匹配（大小写不敏感、空格/下划线等价连字符），中文后缀仍兼容；精确匹配优先，其次包含匹配；全部按 UA 自适应横竖屏，无对应方向回退任意方向；名称不存在返回 404 并提示可用英文后缀示例 |
| `GET /api/image/{id}` | 按 id 取原图（云盘图默认代理流式返回；`?redirect=1` 或后台开启「云盘直链跳转」时 302 跳直链，`?proxy=1` 强制代理） |
| `GET /api/image/{id}/meta` | 元数据：id、宽高、方向、全部文件夹标签、直接父文件夹图集、顶层分类 |
| `GET /api/tags?q=` | 全部文件夹标签与图片数量，可搜索 |
| `GET /api/featured-tags?limit=20` | 按数量取精选标签 |
| `GET /api/tag/{name}/preview` | 该标签 6 张随机预览（id + url） |
| `GET /api/categories` / `GET /api/categories` | 兼容接口：顶层文件夹作为分类列表与数量 |
| `GET /api/galleries?limit=20&offset=0` | 文件夹图集分页（每文件夹一个，image_count 含子级），含 total / page / total_pages / has_prev / has_next；可加 `category`（顶层文件夹）、`tag`（路径任一文件夹）、`q` 筛选 |
| `GET /api/gallery/{id}?limit=100&offset=0` | 文件夹图集详情与该文件夹下全部图片列表 |
| `GET /api/gallery/random?category=` | 随机文件夹图集，`category` 为顶层文件夹 |
| `GET /api/site-config` | 站点名、公告、统计（图片 / 文件夹图集 / 顶层分类 / 标签数） |
| `POST /api/feedback` | 提交反馈 JSON `{name, contact, message}` |

### 英文后缀别名表（内置）

`/api/{slug}` 先查别名表映射到文件夹标签名再匹配，任意层级文件夹名命中即入池；图库里没有对应文件夹标签时返回 404。
可用 `API_ALIASES` 扩展或覆盖（如 `API_ALIASES="美女=girl,夜景=nightview"`）。

| slug | 文件夹标签 | slug | 文件夹标签 | slug | 文件夹标签 |
|---|---|---|---|---|---|
| `random` | 随机（全库） | `beauty` | 美女 | `scenery` | 风景 |
| `sky` | 天空 | `people` | 人物 | `portrait` | 写真 |
| `anime` | 动漫 | `wallpaper` | 壁纸 | `nature` | 自然 |
| `city` | 城市 | `animal` | 动物 | `food` | 美食 |
| `car` | 汽车 | `game` | 游戏 | `movie` | 电影 |
| `star` | 明星 | `model` | 模特 | `jk` | JK |
| `cosplay` | Cosplay | `japan` | 日本 | `korea` | 韩国 |
| `ocean` | 海洋 | `mountain` | 山 | `flower` | 花 |
| `snow` | 雪 | `night` | 夜景 | `street` | 街景 |
| `architecture` | 建筑 | `travel` | 旅行 | `photography` | 摄影 |
| `illustration` | 插画 | `acg` | 二次元 | `pet` | 萌宠 |
| `cat` | 猫 | `dog` | 狗 | `girl` | 女孩 |
| `boy` | 男孩 | `couple` | 情侣 | `wedding` | 婚纱 |
| `hanfu` | 汉服 | `qipao` | 旗袍 | `swimsuit` | 泳装 |
| `uniform` | 制服 | `school` | 校服 | `loli` | 萝莉 |
| `lady` | 御姐 | `handsome` | 帅哥 | `muscle` | 肌肉 |
| `fitness` | 健身 | `sports` | 运动 | `music` | 音乐 |
| `dance` | 舞蹈 | `painting` | 绘画 | `calligraphy` | 书法 |
| `tech` | 科技 | `space` | 太空 | `starry` | 星空 |
| `sunset` | 日落 | `sunrise` | 日出 | `forest` | 森林 |
| `desert` | 沙漠 | `lake` | 湖泊 | `river` | 河流 |
| `waterfall` | 瀑布 | `island` | 岛屿 | `village` | 乡村 |
| `town` | 古镇 | `temple` | 寺庙 | `church` | 教堂 |
| `bridge` | 桥梁 | `train` | 火车 | `airplane` | 飞机 |
| `motorcycle` | 摩托 | `coffee` | 咖啡 | `tea` | 茶 |
| `wine` | 酒 | `dessert` | 甜点 | `fruit` | 水果 |
| `vegetable` | 蔬菜 | `default` | 默认 | | |

### 随机接口筛选参数

| 参数 | 说明 |
|---|---|
| `orientation` | `portrait` 竖屏 / `landscape` 横屏 |
| `tag` / `category` | 指定文件夹标签（任意层级）/ 顶层分类，逗号多值（任一命中） |
| `include_tag` / `include_category` | 包含文件夹标签 / 顶层分类，逗号多值 |
| `exclude_tag` / `exclude_category` | 排除文件夹标签 / 顶层分类，逗号多值 |
| `format=json` | 返回元数据 JSON，不带则直接返回图片流 |
| `redirect=1` | 云盘图临时 302 跳云盘直链（默认代理流式出图，防 CDN 防盗链 403） |
| `proxy=1` | 云盘图强制代理流式出图（兼容参数，优先于后台直链开关与 `redirect=1`） |
| `crop` | 中心裁剪比例：`portrait`（9:16）/ `landscape`（16:9）/ `1:1` / `9:16` / `16:9` / `4:3` / `3:4` 等任意比例，横图可裁竖版、竖图可裁横版；输出 JPEG |
| `w` | 限宽缩放（等比，不放大），如 `w=1080`；可与 `crop` 组合，如 `?crop=9:16&w=1080` |

`crop` / `w` 适用于所有出图接口（`/random`、`/pc`、`/mobile`、`/api/{slug}`、`/api/image/{id}`），本地图与云盘图都可处理（云盘图代理抓取处理）。仅 jpg/png/gif 可解码处理（动画 gif 取首帧）；webp/avif 无法解码时原样出图并带响应头 `X-Crop: unsupported`，不报错。处理结果带缓存头并进内存 LRU 缓存，重复请求不重复计算。

示例：

```bash
curl "http://localhost:8899/api/random?orientation=landscape&format=json"
curl "http://localhost:8899/random?tag=山,水&exclude_category=人物" -o out.jpg
curl "http://localhost:8899/api/beauty" -o out.jpg        # 英文后缀，自适应横竖屏
curl "http://localhost:8899/api/scenery?format=json"      # 按文件夹标签，返回元数据
curl "http://localhost:8899/api/beauty?crop=9:16&w=1080" -o out.jpg  # 横图裁竖版并限宽 1080
```

```html
<img src="http://localhost:8899/random" alt="随机图片">
```

无符合条件图片返回 `404`，超过限流返回 `429`（带 `Retry-After`）。

## 页面

- `/` 首页：统计、随机预览（可换一张、方向与标签筛选）、热门标签、精选标签、接口文档、示例、FAQ、反馈弹窗
- `/tags` 全部标签：搜索过滤、A–Z 与 # 字母索引、点标签预览 6 张并打开原图
- `/admin` 管理后端：首次部署注册管理员账号，之后登录设置本地/云盘路径等（见上）

界面简洁，深浅色跟随系统，移动端可用。

## 说明

- 图片 id 为相对路径哈希（云盘图为远程路径哈希），文件不改名 id 不变
- webp 可读尺寸判方向；avif 及读不到尺寸的图片方向为 `unknown`，不参与方向筛选
- 服务只读图片目录，不提供上传与删除

