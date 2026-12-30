package web

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func fakeESIndices(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/_cat/indices":
			w.Write([]byte(`[{"index":"logs-1","health":"green","status":"open","pri":"1","rep":"1","docs.count":"5","store.size":"10kb"}]`))
		case r.URL.Path == "/_cat/shards":
			w.Write([]byte(`[{"index":"logs-1","shard":"0","prirep":"p","state":"STARTED","node":"n1"}]`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/_refresh"):
			w.Write([]byte(`{}`))
		case r.Method == http.MethodDelete:
			w.Write([]byte(`{"acknowledged":true}`))
		case r.URL.Path == "/logs-1/_settings":
			w.Write([]byte(`{"logs-1":{"settings":{"index.number_of_shards":"1"},"defaults":{"index.codec":"LZ4"}}}`))
		case r.URL.Path == "/logs-1":
			w.Write([]byte(`{"logs-1":{"settings":{"index":{"number_of_shards":"1"}}}}`))
		default:
			w.Write([]byte(`{}`))
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func get(t *testing.T, s *Server, cookie *http.Cookie, path string) (*httptest.ResponseRecorder, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	body, _ := io.ReadAll(rec.Body)
	return rec, string(body)
}

func post(t *testing.T, s *Server, cookie *http.Cookie, path string, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

func TestIndicesRBACVisibility(t *testing.T) {
	esrv := fakeESIndices(t)
	s, codec := testServer(t, esrv.URL)

	// dev-only role has only "view": no create form, no action buttons
	_, viewerBody := get(t, s, sessionCookieFor(t, codec, "dev", "dev-only"), "/c/dev/indices")
	if strings.Contains(viewerBody, "Create index") || strings.Contains(viewerBody, "forcemerge") {
		t.Error("viewer sees write controls")
	}
	if !strings.Contains(viewerBody, "logs-1") {
		t.Error("viewer missing index list")
	}

	// admin sees write controls
	_, adminBody := get(t, s, sessionCookieFor(t, codec, "root", "admin"), "/c/dev/indices")
	for _, want := range []string{"Create index", "refresh", "forcemerge", "close"} {
		if !strings.Contains(adminBody, want) {
			t.Errorf("admin missing %q", want)
		}
	}
}

func TestIndexActionRBACEnforced(t *testing.T) {
	esrv := fakeESIndices(t)
	s, codec := testServer(t, esrv.URL)

	// viewer blocked server-side even if they forge the request
	rec := post(t, s, sessionCookieFor(t, codec, "dev", "dev-only"), "/c/dev/indices/logs-1/refresh", url.Values{})
	if rec.Code != http.StatusForbidden {
		t.Errorf("viewer refresh = %d, want 403", rec.Code)
	}

	rec = post(t, s, sessionCookieFor(t, codec, "root", "admin"), "/c/dev/indices/logs-1/refresh", url.Values{})
	if rec.Code != http.StatusSeeOther {
		t.Errorf("admin refresh = %d, want 303", rec.Code)
	}
}

func TestDeleteRequiresConfirmation(t *testing.T) {
	esrv := fakeESIndices(t)
	s, codec := testServer(t, esrv.URL)
	admin := sessionCookieFor(t, codec, "root", "admin")

	rec := post(t, s, admin, "/c/dev/indices/logs-1/delete", url.Values{"confirm": {"wrong-name"}})
	if loc := rec.Header().Get("Location"); !strings.Contains(loc, "confirm") {
		t.Errorf("mismatched confirmation proceeded: %q", loc)
	}

	rec = post(t, s, admin, "/c/dev/indices/logs-1/delete", url.Values{"confirm": {"logs-1"}})
	if loc := rec.Header().Get("Location"); !strings.Contains(loc, "delete+logs-1") {
		t.Errorf("confirmed delete failed: %q", loc)
	}
}

func TestIndexDetailPage(t *testing.T) {
	esrv := fakeESIndices(t)
	s, codec := testServer(t, esrv.URL)

	_, body := get(t, s, sessionCookieFor(t, codec, "root", "admin"), "/c/dev/indices/logs-1")
	if !strings.Contains(body, "number_of_shards") || !strings.Contains(body, "Delete index") {
		t.Error("detail page incomplete for admin")
	}
	// settings table shows explicit values and ES defaults, each labelled
	for _, want := range []string{"index.number_of_shards", "index.codec", "LZ4", ">default<", ">set<"} {
		if !strings.Contains(body, want) {
			t.Errorf("settings table missing %q", want)
		}
	}

	_, viewerBody := get(t, s, sessionCookieFor(t, codec, "dev", "dev-only"), "/c/dev/indices/logs-1")
	if strings.Contains(viewerBody, "Delete index") {
		t.Error("viewer sees delete form")
	}
}

func TestIndexSettingPut(t *testing.T) {
	var gotPath, gotBody string
	esrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/_settings") {
			gotPath = r.URL.Path
			b, _ := io.ReadAll(r.Body)
			gotBody = string(b)
		}
		w.Write([]byte(`{"acknowledged":true}`))
	}))
	t.Cleanup(esrv.Close)
	s, codec := testServer(t, esrv.URL)
	admin := sessionCookieFor(t, codec, "root", "admin")

	rec := post(t, s, admin, "/c/dev/indices/logs-1/settings",
		url.Values{"key": {"index.number_of_replicas"}, "value": {"2"}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, want 303", rec.Code)
	}
	if gotPath != "/logs-1/_settings" {
		t.Errorf("path = %q", gotPath)
	}
	if gotBody != `{"index.number_of_replicas":"2"}` {
		t.Errorf("body = %s", gotBody)
	}
	if loc := rec.Header().Get("Location"); !strings.Contains(loc, "set+index.number_of_replicas") {
		t.Errorf("notice = %q", loc)
	}

	// empty value resets: ES takes null, and the notice says reset
	rec = post(t, s, admin, "/c/dev/indices/logs-1/settings",
		url.Values{"key": {"index.refresh_interval"}, "value": {""}})
	if gotBody != `{"index.refresh_interval":null}` {
		t.Errorf("reset body = %s", gotBody)
	}
	if loc := rec.Header().Get("Location"); !strings.Contains(loc, "reset+index.refresh_interval") {
		t.Errorf("reset notice = %q", loc)
	}

	// bad key never reaches ES
	gotBody = ""
	rec = post(t, s, admin, "/c/dev/indices/logs-1/settings",
		url.Values{"key": {"index.bad key"}, "value": {"x"}})
	if gotBody != "" {
		t.Errorf("bad key sent to ES: %s", gotBody)
	}
	if loc := rec.Header().Get("Location"); !strings.Contains(loc, "invalid+setting+key") {
		t.Errorf("bad key notice = %q", loc)
	}

	// viewer blocked server-side
	rec = post(t, s, sessionCookieFor(t, codec, "dev", "dev-only"), "/c/dev/indices/logs-1/settings",
		url.Values{"key": {"index.number_of_replicas"}, "value": {"0"}})
	if rec.Code != http.StatusForbidden {
		t.Errorf("viewer setting put = %d, want 403", rec.Code)
	}
}

// The settings route must win over the generic {action} route, which would
// otherwise treat "settings" as an unknown index action.
func TestIndexSettingsRouteBeatsActionRoute(t *testing.T) {
	esrv := fakeESIndices(t)
	s, codec := testServer(t, esrv.URL)

	rec := post(t, s, sessionCookieFor(t, codec, "root", "admin"), "/c/dev/indices/logs-1/settings",
		url.Values{"key": {"index.number_of_replicas"}, "value": {"1"}})
	if loc := rec.Header().Get("Location"); strings.Contains(loc, "unknown+action") {
		t.Errorf("settings was routed to handleIndexAction: %q", loc)
	}
}

func TestCatPage(t *testing.T) {
	esrv := fakeESIndices(t)
	s, codec := testServer(t, esrv.URL)
	viewer := sessionCookieFor(t, codec, "dev", "dev-only")

	rec, body := get(t, s, viewer, "/c/dev/cat/shards")
	if rec.Code != http.StatusOK || !strings.Contains(body, "STARTED") {
		t.Errorf("cat page: status=%d", rec.Code)
	}

	rec, _ = get(t, s, viewer, "/c/dev/cat/not-an-endpoint")
	if rec.Code != http.StatusNotFound {
		t.Errorf("bad endpoint = %d, want 404", rec.Code)
	}
}

func fakeESManyIndices(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/_cat/indices":
			w.Write([]byte(`[
				{"index":"logs-a","health":"green","status":"open","pri":"1","rep":"1","docs.count":"9","store.size":"900kb"},
				{"index":"logs-b","health":"red","status":"open","pri":"3","rep":"1","docs.count":"100","store.size":"2gb"},
				{"index":"metrics","health":"yellow","status":"open","pri":"2","rep":"1","docs.count":"10","store.size":"5mb"}]`))
		case "/_cat/nodes":
			w.Write([]byte(`[{"name":"n10","heap.percent":"9"},{"name":"n2","heap.percent":"80"},{"name":"n3","heap.percent":"10"}]`))
		default:
			w.Write([]byte(`{}`))
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func order(body string, names ...string) []int {
	var out []int
	for _, n := range names {
		out = append(out, strings.Index(body, n))
	}
	return out
}

func TestIndicesSortAndFilter(t *testing.T) {
	esrv := fakeESManyIndices(t)
	s, codec := testServer(t, esrv.URL)
	root := sessionCookieFor(t, codec, "root", "admin")

	_, body := get(t, s, root, "/c/dev/indices?sort=size")
	if p := order(body, ">logs-b<", ">metrics<", ">logs-a<"); !(p[0] < p[1] && p[1] < p[2]) {
		t.Errorf("size desc order wrong: %v", p)
	}
	_, body = get(t, s, root, "/c/dev/indices?sort=docs&dir=asc")
	if p := order(body, ">logs-a<", ">metrics<", ">logs-b<"); !(p[0] < p[1] && p[1] < p[2]) {
		t.Errorf("docs asc must be numeric (9 < 10 < 100): %v", p)
	}
	_, body = get(t, s, root, "/c/dev/indices?health=red")
	if !strings.Contains(body, ">logs-b<") || strings.Contains(body, ">metrics<") || !strings.Contains(body, "1 of 3") {
		t.Error("health filter not applied")
	}
	_, body = get(t, s, root, "/c/dev/indices?q=LOGS")
	if strings.Contains(body, ">metrics<") || !strings.Contains(body, `<option value="metrics">`) {
		t.Error("name filter wrong, or it trimmed the suggestions")
	}
}

func TestCatSortAndFilter(t *testing.T) {
	esrv := fakeESManyIndices(t)
	s, codec := testServer(t, esrv.URL)
	root := sessionCookieFor(t, codec, "root", "admin")

	_, body := get(t, s, root, "/c/dev/cat/nodes")
	if p := order(body, ">n10<", ">n2<", ">n3<"); !(p[0] < p[1] && p[1] < p[2]) {
		t.Errorf("unsorted must keep ES order: %v", p)
	}
	_, body = get(t, s, root, "/c/dev/cat/nodes?sort=heap.percent&dir=desc")
	if p := order(body, ">n2<", ">n3<", ">n10<"); !(p[0] < p[1] && p[1] < p[2]) {
		t.Errorf("heap desc must be numeric: %v", p)
	}
	_, body = get(t, s, root, "/c/dev/cat/nodes?sort=no-such-column")
	if p := order(body, ">n10<", ">n2<", ">n3<"); !(p[0] < p[1] && p[1] < p[2]) {
		t.Errorf("unknown column must be ignored: %v", p)
	}
	_, body = get(t, s, root, "/c/dev/cat/nodes?q=80")
	if !strings.Contains(body, ">n2<") || strings.Contains(body, ">n3<") {
		t.Error("row filter not applied")
	}
}

// Acting on a row must return to the same filtered page, and the state is
// re-validated on the way: nothing outside the allowlist reaches Location.
func TestIndexActionKeepsListState(t *testing.T) {
	esrv := fakeESIndices(t)
	s, codec := testServer(t, esrv.URL)
	admin := sessionCookieFor(t, codec, "root", "admin")

	_, body := get(t, s, admin, "/c/dev/indices?q=logs&health=green&sort=size&dir=desc&refresh=30")
	if !strings.Contains(body, `action="/c/dev/indices/logs-1/refresh?dir=desc&amp;health=green&amp;q=logs&amp;refresh=30&amp;sort=size"`) {
		t.Error("row action does not carry the list state")
	}

	for query, want := range map[string]string{
		"":                            "/c/dev/indices?notice=refresh+logs-1%3A+ok",
		"?q=logs&page=3&health=green": "/c/dev/indices?health=green&page=3&q=logs&notice=refresh+logs-1%3A+ok",
		"?sort=//evil.example&health=x&next=https://evil.example&page=-1": "/c/dev/indices?notice=refresh+logs-1%3A+ok",
	} {
		rec := post(t, s, admin, "/c/dev/indices/logs-1/refresh"+query, url.Values{})
		if got := rec.Header().Get("Location"); got != want {
			t.Errorf("%q: Location = %q, want %q", query, got, want)
		}
	}
}

func TestCatPages(t *testing.T) {
	var rows []string
	for i := range 101 {
		rows = append(rows, fmt.Sprintf(`{"index":"ix-%03d","shard":"0"}`, i))
	}
	esrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "[%s]", strings.Join(rows, ","))
	}))
	t.Cleanup(esrv.Close)
	s, codec := testServer(t, esrv.URL)
	root := sessionCookieFor(t, codec, "root", "admin")

	_, body := get(t, s, root, "/c/dev/cat/shards")
	if strings.Contains(body, ">ix-100<") || !strings.Contains(body, "_cat/shards (101)") || !strings.Contains(body, `href="?page=2"`) {
		t.Error("first page must hold 100 rows, count all 101 and link to page 2")
	}
	_, body = get(t, s, root, "/c/dev/cat/shards?page=2")
	if !strings.Contains(body, ">ix-100<") || strings.Contains(body, ">ix-099<") {
		t.Error("second page wrong")
	}
	_, body = get(t, s, root, "/c/dev/cat/shards?q=ix-100")
	if !strings.Contains(body, ">ix-100<") || !strings.Contains(body, "(1 of 101)") {
		t.Error("filter must search every page")
	}
}
