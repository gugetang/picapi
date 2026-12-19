package main

import "strings"

// Built-in folder-tag name -> English slug aliases for /api/{slug}
// suffixes, e.g. /api/beauty serves the 美女 folder tag and /api/scenery
// serves 风景. Chinese suffixes (/api/美女) keep working; the English
// form is what the docs advertise. Extend or override with the
// API_ALIASES env var: comma-separated name=slug pairs,
// e.g. API_ALIASES="美女=girl,夜景=nightview".
var builtinAliases = [][2]string{
	{"随机", "random"},
	{"美女", "beauty"},
	{"风景", "scenery"},
	{"天空", "sky"},
	{"人物", "people"},
	{"写真", "portrait"},
	{"动漫", "anime"},
	{"壁纸", "wallpaper"},
	{"自然", "nature"},
	{"城市", "city"},
	{"动物", "animal"},
	{"美食", "food"},
	{"汽车", "car"},
	{"游戏", "game"},
	{"电影", "movie"},
	{"明星", "star"},
	{"模特", "model"},
	{"JK", "jk"},
	{"Cosplay", "cosplay"},
	{"日本", "japan"},
	{"韩国", "korea"},
	{"海洋", "ocean"},
	{"山", "mountain"},
	{"花", "flower"},
	{"雪", "snow"},
	{"夜景", "night"},
	{"街景", "street"},
	{"建筑", "architecture"},
	{"旅行", "travel"},
	{"摄影", "photography"},
	{"插画", "illustration"},
	{"二次元", "acg"},
	{"萌宠", "pet"},
	{"猫", "cat"},
	{"狗", "dog"},
	{"女孩", "girl"},
	{"男孩", "boy"},
	{"情侣", "couple"},
	{"婚纱", "wedding"},
	{"汉服", "hanfu"},
	{"旗袍", "qipao"},
	{"泳装", "swimsuit"},
	{"制服", "uniform"},
	{"校服", "school"},
	{"萝莉", "loli"},
	{"御姐", "lady"},
	{"帅哥", "handsome"},
	{"肌肉", "muscle"},
	{"健身", "fitness"},
	{"运动", "sports"},
	{"音乐", "music"},
	{"舞蹈", "dance"},
	{"绘画", "painting"},
	{"书法", "calligraphy"},
	{"科技", "tech"},
	{"太空", "space"},
	{"星空", "starry"},
	{"日落", "sunset"},
	{"日出", "sunrise"},
	{"森林", "forest"},
	{"沙漠", "desert"},
	{"湖泊", "lake"},
	{"河流", "river"},
	{"瀑布", "waterfall"},
	{"岛屿", "island"},
	{"乡村", "village"},
	{"古镇", "town"},
	{"寺庙", "temple"},
	{"教堂", "church"},
	{"桥梁", "bridge"},
	{"火车", "train"},
	{"飞机", "airplane"},
	{"摩托", "motorcycle"},
	{"咖啡", "coffee"},
	{"茶", "tea"},
	{"酒", "wine"},
	{"甜点", "dessert"},
	{"水果", "fruit"},
	{"蔬菜", "vegetable"},
	{"默认", "default"},
}

// reservedSlugs are literal /api routes; an alias can never shadow them.
var reservedSlugs = map[string]bool{"random": true, "categories": true, "feedback": true}

// parseAPIAliases parses API_ALIASES ("name=slug,name=slug") into a
// slug -> name map. Invalid pairs and reserved slugs are skipped.
func parseAPIAliases(s string) map[string]string {
	out := map[string]string{}
	for _, pair := range strings.Split(s, ",") {
		name, slug, ok := strings.Cut(pair, "=")
		name = strings.TrimSpace(name)
		slug = slugifyName(strings.TrimSpace(slug))
		if !ok || name == "" || slug == "" || reservedSlugs[slug] || !isASCIISlug(slug) {
			continue
		}
		out[slug] = name
	}
	return out
}

// aliasMaps merges the built-in table with the server's custom aliases
// (custom wins) and returns slug->name plus the reverse name->slug.
// In the reverse map custom entries also win, so examples advertise the
// slug the operator chose.
func (s *server) aliasMaps() (slugToName, nameToSlug map[string]string) {
	slugToName = make(map[string]string, len(builtinAliases)+len(s.aliases))
	nameToSlug = make(map[string]string, len(builtinAliases)+len(s.aliases))
	for _, p := range builtinAliases {
		slugToName[p[1]] = p[0]
		nameToSlug[p[0]] = p[1]
	}
	for slug, name := range s.aliases {
		slugToName[slug] = name
		nameToSlug[name] = slug
	}
	return slugToName, nameToSlug
}

// slugifyName normalizes a suffix or directory name for comparison:
// lower-case, spaces and underscores become hyphens, repeated hyphens
// collapse. Non-ASCII names (e.g. Chinese) pass through unchanged apart
// from case folding.
func slugifyName(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	lastHyphen := false
	for _, r := range s {
		if r == ' ' || r == '_' || r == '-' {
			if !lastHyphen && b.Len() > 0 {
				b.WriteByte('-')
				lastHyphen = true
			}
			continue
		}
		b.WriteRune(r)
		lastHyphen = false
	}
	return strings.Trim(b.String(), "-")
}

func isASCIISlug(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
			return false
		}
	}
	return true
}

// exampleSlug renders a folder-tag name as the suffix to advertise:
// its alias slug when known, its slugified form when already ASCII
// (e.g. "My Photos" -> "my-photos"), otherwise the name itself.
func exampleSlug(name string, nameToSlug map[string]string) string {
	if slug, ok := nameToSlug[name]; ok {
		return slug
	}
	if slug := slugifyName(name); isASCIISlug(slug) {
		return slug
	}
	return name
}
