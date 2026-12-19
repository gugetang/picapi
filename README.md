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

六种方式任选其一。共同点：图片源二选一或并存——本地目录 `PIC_DIR`，或 OpenList 云盘 `OPENLIST_*`；端口默认 `8899`。部署后验证：

```bash
curl -I http://localhost:8899/random        # 返回 200（云盘图为 302 跳直链）即正常
curl "http://localhost:8899/v1/site-config"  # 查看图片 / 标签统计
```

### 方式一：Docker Compose 拉镜像（推荐）

前置条件：已装 Docker 与 Compose 插件。无需 clone 源码，新建目录放 `docker-compose.yml` 即可。

本地图片目录版：

```yaml
services:
  picapi:
    image: ghcr.io/gugetang/picapi:latest
    container_name: picapi
    restart: unless-stopped
    ports:
      - "8899:8899"
    environment:
      PIC_DIR: /photos
      AUTO_CROP: "0"          # 设为 "1" 按设备自动裁剪横竖版
    volumes:
      - ./photos:/photos:ro   # 把 ./photos 换成你的图片目录，只读挂载
      - ./data:/data          # 反馈与云盘尺寸缓存
```

OpenList 纯云盘版（不占本地磁盘存图）：

```yaml
services:
  picapi:
    image: ghcr.io/gugetang/picapi:latest
    container_name: picapi
    restart: unless-stopped
    ports:
      - "8899:8899"
    environment:
      PIC_DIR: ""                              # 留空禁用本地源
      OPENLIST_URL: "https://pan.example.com"  # 你的 OpenList 地址
      OPENLIST_TOKEN: "你的token"               # 或用 OPENLIST_USERNAME / OPENLIST_PASSWORD
      OPENLIST_DIR: "/115Drive/Images"         # 云盘图片根目录
      AUTO_CROP: "0"
    volumes:
      - ./data:/data
```

```bash
mkdir -p photos data   # 云盘版只需 data
docker compose up -d
docker compose logs -f picapi   # 看索引日志
# 更新：docker compose pull && docker compose up -d
```

本地与云盘并存：本地版 compose 里再加 `OPENLIST_*` 四项即可，索引自动合并。

### 方式二：Docker 本地构建

前置条件：已装 Docker 与 Compose 插件。适合改过源码或拉不到镜像时。

```bash
git clone https://github.com/gugetang/picapi.git
cd picapi
mkdir -p photos data
# 把图片放进 photos/，或在 docker-compose.yml 里填 OPENLIST_* 用云盘
docker compose up -d --build
```

仓库自带 `docker-compose.yml` 已含全部 env 透传，可用同目录 `.env` 文件覆盖（如 `PORT=9000`、`AUTO_CROP=1`）。更新：`git pull && docker compose up -d --build`。

### 方式三：二进制直接运行

前置条件：Go 1.23+ 自行编译，或从 GitHub Releases 下载对应平台二进制（amd64 / arm64）。

```bash
git clone https://github.com/gugetang/picapi.git
cd picapi
go build -o picapi .

# 本地图库
PIC_DIR=./photos PORT=8899 ./picapi

# 纯云盘图库
PIC_DIR="" OPENLIST_URL=https://pan.example.com OPENLIST_TOKEN=你的token \
  OPENLIST_DIR=/115Drive/Images PORT=8899 ./picapi

# 后台运行
nohup env PIC_DIR=./photos PORT=8899 AUTO_CROP=1 ./picapi > picapi.log 2>&1 &
```

前端已内嵌二进制，无需额外静态文件；`DATA_DIR` 默认 `./data` 自动创建。

### 方式四：systemd 服务（开机自启）

前置条件：Linux + systemd，二进制已按方式三编译好。把二进制放到 `/opt/picapi/picapi`，图片放 `/opt/picapi/photos`（或改用云盘 env）：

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
# 纯云盘则改：Environment=PIC_DIR=
# Environment=OPENLIST_URL=https://pan.example.com
# Environment=OPENLIST_TOKEN=你的token
# Environment=OPENLIST_DIR=/115Drive/Images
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
2. 把方式一的 compose 内容粘贴进去：本地版把 `./photos` 改为服务器上图片目录的绝对路径（如 `/opt/picapi/photos:/photos:ro`），`./data` 同理改绝对路径；云盘版填好 `OPENLIST_*`。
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

说明：云盘图默认 302 跳云盘直链，反代不转发图片流量；带 `crop`/`w` 参数或 `?proxy=1` 时由 picapi 代理出图，经反代返回。限流按来源 IP 统计，反代需透传 `X-Forwarded-For`（上面示例已含，Caddy 默认透传）。


### 环境变量

| 变量 | 默认值 | 说明 |
|---|---|---|
| `PORT` | `8899` | 监听端口 |
| `PIC_DIR` | `./photos` | 本地图片目录（只读即可）；设为空字符串则禁用本地源（纯云盘模式） |
| `OPENLIST_URL` | 空 | OpenList 地址，如 `https://pan.example.com`；设置后启用云盘源 |
| `OPENLIST_TOKEN` | 空 | OpenList API token（与账号密码二选一，token 优先） |
| `OPENLIST_USERNAME` / `OPENLIST_PASSWORD` | 空 | OpenList 账号密码，自动登录换 token，过期自动重登 |
| `OPENLIST_DIR` | `/` | 云盘图片根目录，如 `/115Drive/Images` |
| `DATA_DIR` | `./data` | 数据目录（反馈文件、云盘尺寸缓存 `dims-cache.json`） |
| `SITE_NAME` | `Alilang 图片 API` | 站点名称 |
| `SITE_ANNOUNCEMENT` | 空 | 首页公告 |
| `RESCAN_SEC` | `60` | 重扫间隔（秒） |
| `RATE_LIMIT` | `100/300` | 单 IP 限流：次数/秒，如 `100/300`、`50/1m` |
| `API_ALIASES` | 空 | 自定义英文后缀别名，逗号分隔 `名称=slug`，如 `美女=girl,夜景=nightview`；覆盖内置别名表 |
| `JPEG_QUALITY` | `85` | 裁剪/缩放后输出 JPEG 的质量（1-100） |
| `AUTO_CROP` | `0` | 设为 `1` 时按设备自动裁剪：手机拿到横图裁 9:16 竖版、电脑拿到竖图裁 16:9 横版；显式 `crop` 参数优先 |
| `CROP_CACHE_MAX` | `128` | 裁剪/缩放结果内存 LRU 缓存条数，`0` 禁用 |
| `ADMIN_PASSWORD` | 空 | 可选恢复密码：设置后可用它登录 `/admin`（任意用户名）并在设置页重置管理员密码；不设置不影响首次注册 |
| `BROWSE_ROOT` | `/` | 管理后端本地路径浏览的允许根目录，浏览与点选不能超出此目录 |
| `AI_ENABLED` | `0` | 设为 `1` 启用 AI 自动识别打标签（还需 `AI_API_KEY`，见「AI 自动识别」） |
| `AI_PROVIDER` | `openai` | AI 提供商：`openai`（OpenAI 兼容接口）或 `anthropic`（Claude Messages API） |
| `AI_BASE_URL` | 按提供商 | 接口地址；openai 默认 `https://api.openai.com/v1`，anthropic 默认 `https://api.anthropic.com` |
| `AI_API_KEY` | 空 | AI 接口 Key，未填不识别；也可在 `/admin` 设置页填写 |
| `AI_MODEL` | 按提供商 | 模型名；openai 默认 `gpt-4o-mini`，anthropic 默认 `claude-haiku-4-5` |
| `AI_CONCURRENCY` | `2` | AI 识别并发（1-16） |
| `AI_DAILY_LIMIT` | `0` | AI 单日调用上限，`0` 不限；防成本失控 |

## 管理后端（/admin）

首次部署后打开 `/admin`，会自动跳转注册页：注册管理员用户名 + 密码
（密码以 PBKDF2 哈希存 `DATA_DIR/admin.json`，权限 0600，不存明文）。
注册完成后注册入口自动关闭，之后访问 `/admin` 只能登录；再次访问注册
接口会返回「已初始化」。首页页脚有「设置」入口。

登录后可在页面里设置，保存后立即重新扫描索引生效、无需重启：

- **本地图片路径**：可点「浏览…」在服务器目录中点选（受 `BROWSE_ROOT`
  限制，默认 `/`；Docker 部署时即容器内文件系统，图片目录需先挂载进容器）；
  留空为纯云盘模式。填写的路径会校验存在且为目录。
- **OpenList 云盘**：地址、Token 或账号密码、云盘图片路径（可点「浏览…」
  按云盘文件夹点选，未保存的地址/凭证也可先浏览再保存）。
- 站点名、公告、按设备自动裁剪开关、单 IP 限流、重扫间隔。
- AI 自动识别：开关、提供商（OpenAI 兼容 / Anthropic Claude）、接口地址、
  API Key（不回显）、模型、并发、单日上限，并显示识别进度。
- 修改管理员密码。

设置持久化到 `DATA_DIR/settings.json`（0600，原子写入），优先级：
**UI 设置 > 环境变量 > 默认值**。Token / OpenList 密码在页面只显示
「已设置」，不回显明文，留空不修改，勾选清除才删除。
忘记管理员密码时，可临时设置环境变量 `ADMIN_PASSWORD` 重启，
用它登录（任意用户名）后在设置页重置密码，再移除该变量。

## 云盘图片源（OpenList）

设置 `OPENLIST_URL` 后，服务通过 OpenList API 递归读取 `OPENLIST_DIR` 下的图片，
目录模型与本地相同：相对 `OPENLIST_DIR`，路径上每一级文件夹名都是标签，每个文件夹也是一个图集。
隐藏文件跳过，密码目录跳过；定时重扫同 `RESCAN_SEC`，API 失败时保留上一轮索引不清空。

本地与云盘可并存合并索引；同名文件夹合并为同一标签并累计数量，文件夹图集按来源隔离（本地与云盘的同路径文件夹是两个图集）。
云盘图片出图为 302 跳转到云盘直链（签名链接带缓存，过期前自动刷新），
加 `?proxy=1` 则由本服务代理流式返回。云盘图片的宽高在索引后由后台探测：
只用 Range 请求取每张图前 64KB 解析图片头（不下载整图，8 并发），结果缓存到
`DATA_DIR/dims-cache.json`（按云盘路径 + 大小 + 修改时间），重启与重扫不重复探测，
只有新图增量探测；探测失败标记后 24 小时内不重试。探测完成前方向为 `unknown`
（`/random` 自适应无匹配时回退任意方向），完成后云盘图正常参与横竖屏筛选，
`/pc`、`/mobile`、`/random` 按设备自适应均可选中，meta 返回真实宽高。

纯云盘模式 compose 示例（`PIC_DIR` 留空禁用本地源）：

```yaml
services:
  picapi:
    image: ghcr.io/gugetang/picapi:latest
    container_name: picapi
    restart: unless-stopped
    ports:
      - "8899:8899"
    environment:
      PIC_DIR: ""
      OPENLIST_URL: "https://pan.example.com"
      OPENLIST_TOKEN: "你的token"        # 或用 OPENLIST_USERNAME / OPENLIST_PASSWORD
      OPENLIST_DIR: "/115Drive/Images"
    volumes:
      - ./data:/data
```

token / 密码只从环境变量读取，不写入日志、不下发前端。

## AI 自动识别打标签

可选功能，默认关闭。启用后后台逐张把图片（先缩到长边 512 再发，云盘图
代理抓取后同样处理）送视觉模型识别，返回的标签与文件夹标签合并进索引：
`/v1/tags`、`/api/beauty` 这类英文后缀、标签筛选都包含 AI 标签，图片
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
今日调用）在 `/admin` 设置页和 `/v1/site-config` 的 `ai` 字段可见。

两种接法，env 或 `/admin` 设置页配置均可（UI 设置优先）：

**接法一：OpenAI 兼容接口**（OpenAI 官方及各类兼容网关）

```bash
AI_ENABLED=1
AI_PROVIDER=openai
AI_BASE_URL=https://api.openai.com/v1   # 兼容网关填到其 /v1 为止
AI_API_KEY=sk-...
AI_MODEL=gpt-4o-mini                    # 可换任意支持看图的模型
```

**接法二：Anthropic Claude**（Messages API）

```bash
AI_ENABLED=1
AI_PROVIDER=anthropic
AI_BASE_URL=https://api.anthropic.com   # 可留空用默认
AI_API_KEY=sk-ant-...
AI_MODEL=claude-haiku-4-5               # 可换其他 Claude 模型
```

成本提示：每张图一次调用，图片已缩到 512 长边，单次输入量很小；
用 `gpt-4o-mini` / `claude-haiku-4-5` 这类小模型，千张图通常只要
几毛到几元（以服务商定价为准）。图库很大时建议先设 `AI_DAILY_LIMIT`
（如每天 500 张）分批识别，避免一次跑出大账单；开关关闭或 Key 未填
时完全不调用。webp 原图直发（标准库无法解码缩放），avif 本地图跳过
并标记，云盘 avif 发直链给模型。

## 接口

全部 GET（反馈为 POST），返回图片流或 JSON。

| 接口 | 说明 |
|---|---|
| `GET /random` | 随机图片，按 UA 自动横竖屏 |
| `GET /pc` / `GET /mobile` | 随机横屏 / 竖屏 |
| `GET /v1/random` | 同 `/random` |
| `GET /api/random` | 兼容别名 |
| `GET /api/{slug}` | 英文后缀随机图，如 `/api/beauty`（美女）、`/api/scenery`（风景）、`/api/sky`（天空）；内置常用文件夹标签中英别名表（见下），文件夹名本身是英文时直接匹配（大小写不敏感、空格/下划线等价连字符），中文后缀仍兼容；精确匹配优先，其次包含匹配；全部按 UA 自适应横竖屏，无对应方向回退任意方向；名称不存在返回 404 并提示可用英文后缀示例 |
| `GET /v1/image/{id}` | 按 id 取原图（本地带缓存头；云盘图 302 跳直链，`?proxy=1` 代理流） |
| `GET /v1/image/{id}/meta` | 元数据：id、宽高、方向、全部文件夹标签、直接父文件夹图集、顶层分类 |
| `GET /v1/tags?q=` | 全部文件夹标签与图片数量，可搜索 |
| `GET /v1/featured-tags?limit=20` | 按数量取精选标签 |
| `GET /v1/tag/{name}/preview` | 该标签 6 张随机预览（id + url） |
| `GET /v1/categories` / `GET /api/categories` | 兼容接口：顶层文件夹作为分类列表与数量 |
| `GET /v1/galleries?limit=20&offset=0` | 文件夹图集分页（每文件夹一个，image_count 含子级），含 total / page / total_pages / has_prev / has_next；可加 `category`（顶层文件夹）、`tag`（路径任一文件夹）、`q` 筛选 |
| `GET /v1/gallery/{id}?limit=100&offset=0` | 文件夹图集详情与该文件夹下全部图片列表 |
| `GET /v1/gallery/random?category=` | 随机文件夹图集，`category` 为顶层文件夹 |
| `GET /v1/site-config` | 站点名、公告、统计（图片 / 文件夹图集 / 顶层分类 / 标签数） |
| `POST /v1/feedback` | 提交反馈 JSON `{name, contact, message}` |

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
| `crop` | 中心裁剪比例：`portrait`（9:16）/ `landscape`（16:9）/ `1:1` / `9:16` / `16:9` / `4:3` / `3:4` 等任意比例，横图可裁竖版、竖图可裁横版；输出 JPEG |
| `w` | 限宽缩放（等比，不放大），如 `w=1080`；可与 `crop` 组合，如 `?crop=9:16&w=1080` |

`crop` / `w` 适用于所有出图接口（`/random`、`/pc`、`/mobile`、`/api/{slug}`、`/v1/image/{id}`），本地图与云盘图都可处理（云盘图改为代理抓取处理，不再 302）。仅 jpg/png/gif 可解码处理（动画 gif 取首帧）；webp/avif 无法解码时原样出图并带响应头 `X-Crop: unsupported`，不报错。处理结果带缓存头并进内存 LRU 缓存，重复请求不重复计算。

示例：

```bash
curl "http://localhost:8899/v1/random?orientation=landscape&format=json"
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
