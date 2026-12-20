package main

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"
	"time"
)

// aliasServer builds a library with Chinese folder tags 美女/天空/风景 and
// English-named folders.
func aliasServer(t *testing.T) (*server, http.Handler) {
	t.Helper()
	dir := t.TempDir()
	writePNG(t, filepath.Join(dir, "美女", "写真集", "户外", "a.png"), 40, 20) // landscape
	writePNG(t, filepath.Join(dir, "美女", "写真集", "户外", "b.png"), 20, 40) // portrait
	writePNG(t, filepath.Join(dir, "天空", "云集", "白云", "c.png"), 40, 20)  // landscape
	writePNG(t, filepath.Join(dir, "风景", "山水集", "山", "d.png"), 20, 40)  // portrait
	writePNG(t, filepath.Join(dir, "My Photos", "Trip", "street_view", "e.png"), 40, 20)
	store := NewStore(dir)
	if err := store.Scan(); err != nil {
		t.Fatal(err)
	}
	srv := &server{store: store, siteName: "测试站", dataDir: t.TempDir()}
	return srv, srv.routes(newRateLimiter(1000, time.Minute))
}

func TestEnglishSlugAliases(t *testing.T) {
	_, h := aliasServer(t)
	// /api/beauty -> 美女, adaptive orientation.
	meta := namedMeta(t, h, "/api/beauty?format=json", desktopUA)
	if meta["category"] != "美女" || meta["orientation"] != "landscape" {
		t.Fatalf("desktop /api/beauty meta %+v", meta)
	}
	meta = namedMeta(t, h, "/api/beauty?format=json", mobileUA)
	if meta["category"] != "美女" || meta["orientation"] != "portrait" {
		t.Fatalf("mobile /api/beauty meta %+v", meta)
	}
	// /api/scenery -> 风景 (only portrait there: desktop falls back).
	meta = namedMeta(t, h, "/api/scenery?format=json", desktopUA)
	if meta["category"] != "风景" || meta["orientation"] != "portrait" {
		t.Fatalf("/api/scenery meta %+v", meta)
	}
	// /api/sky -> 天空; case-insensitive slug.
	meta = namedMeta(t, h, "/api/SKY?format=json", desktopUA)
	if meta["category"] != "天空" {
		t.Fatalf("/api/SKY meta %+v", meta)
	}
	// Middle-folder alias: portrait -> 写真集 hits at any depth.
	meta = namedMeta(t, h, "/api/portrait?format=json", desktopUA)
	if meta["category"] != "美女" || meta["orientation"] != "landscape" {
		t.Fatalf("/api/portrait meta %+v", meta)
	}
	// Deep folder alias: 山 -> mountain.
	meta = namedMeta(t, h, "/api/mountain?format=json", mobileUA)
	if meta["category"] != "风景" {
		t.Fatalf("/api/mountain meta %+v", meta)
	}
	// Chinese suffix still works.
	meta = namedMeta(t, h, "/api/美女?format=json", desktopUA)
	if meta["category"] != "美女" || meta["orientation"] != "landscape" {
		t.Fatalf("/api/美女 meta %+v", meta)
	}
	// Stream form.
	rec := getUA(t, h, "/api/beauty", desktopUA)
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("/api/beauty stream status %d type %s", rec.Code, rec.Header().Get("Content-Type"))
	}
}

func TestEnglishDirectoryDirectMatch(t *testing.T) {
	_, h := aliasServer(t)
	// "My Photos" top folder via hyphen/underscore/case variants.
	for _, path := range []string{"/api/my-photos", "/api/My_Photos", "/api/MY%20PHOTOS"} {
		meta := namedMeta(t, h, path+"?format=json", desktopUA)
		if meta["category"] != "My Photos" {
			t.Fatalf("%s meta %+v", path, meta)
		}
	}
	// "street_view" deep folder via hyphen form.
	meta := namedMeta(t, h, "/api/street-view?format=json", desktopUA)
	tags, _ := meta["tags"].([]any)
	if len(tags) != 3 || tags[2] != "street_view" {
		t.Fatalf("/api/street-view meta %+v", meta)
	}
}

func TestCustomAliasesEnv(t *testing.T) {
	srv, h := aliasServer(t)
	srv.aliases = parseAPIAliases("美女=girl, 天空 = heaven ,badpair,风景=random,=x,美女=")
	if len(srv.aliases) != 2 || srv.aliases["girl"] != "美女" || srv.aliases["heaven"] != "天空" {
		t.Fatalf("parseAPIAliases %+v", srv.aliases)
	}
	meta := namedMeta(t, h, "/api/girl?format=json", desktopUA)
	if meta["category"] != "美女" {
		t.Fatalf("/api/girl meta %+v", meta)
	}
	meta = namedMeta(t, h, "/api/heaven?format=json", desktopUA)
	if meta["category"] != "天空" {
		t.Fatalf("/api/heaven meta %+v", meta)
	}
	// Custom slug wins in 404 examples for that name.
	_, nameToSlug := srv.aliasMaps()
	if got := exampleSlug("美女", nameToSlug); got != "girl" {
		t.Fatalf("exampleSlug 美女 = %s want girl", got)
	}
	if got := exampleSlug("My Photos", nameToSlug); got != "my-photos" {
		t.Fatalf("exampleSlug My Photos = %s want my-photos", got)
	}
	if got := exampleSlug("户外", nameToSlug); got != "户外" {
		t.Fatalf("exampleSlug 户外 = %s want 户外", got)
	}
}

func TestSlugifyName(t *testing.T) {
	cases := map[string]string{
		"Beauty": "beauty", "My Photos": "my-photos", "street_view": "street-view",
		"a--b": "a-b", " JK ": "jk", "美女": "美女",
	}
	for in, want := range cases {
		if got := slugifyName(in); got != want {
			t.Fatalf("slugifyName(%q)=%q want %q", in, got, want)
		}
	}
}

// Tag/category listings carry the /api/{slug} suffix so the homepage can
// build full links (origin + /api/beauty) without the alias table.
func TestTagCategorySlugs(t *testing.T) {
	_, h := aliasServer(t)
	for _, path := range []string{"/api/tags", "/api/featured-tags?limit=30"} {
		rec := get(t, h, path)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status %d", path, rec.Code)
		}
		var body struct {
			Tags []nameCount `json:"tags"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		slugs := map[string]string{}
		for _, tg := range body.Tags {
			if tg.Slug == "" {
				t.Fatalf("%s tag %q has empty slug", path, tg.Name)
			}
			slugs[tg.Name] = tg.Slug
		}
		if slugs["美女"] != "beauty" || slugs["风景"] != "scenery" || slugs["天空"] != "sky" {
			t.Fatalf("%s slugs %v", path, slugs)
		}
		if slugs["My Photos"] != "my-photos" || slugs["写真集"] != "写真集" {
			t.Fatalf("%s slugs %v", path, slugs)
		}
	}
	rec := get(t, h, "/api/categories")
	var cats struct {
		Categories []map[string]any `json:"categories"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &cats); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range cats.Categories {
		if c["name"] == "美女" && c["slug"] == "beauty" {
			found = true
		}
	}
	if !found {
		t.Fatalf("categories missing beauty slug: %v", cats.Categories)
	}
}
