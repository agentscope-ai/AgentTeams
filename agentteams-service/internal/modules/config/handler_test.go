package config

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
)

const testCfgPrefix = "/internal/v1/config"

func newTestServer(t *testing.T) (sqlmock.Sqlmock, *http.ServeMux) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	h := &Handler{Store: &Store{DB: db, Now: func() time.Time { return cfgTestNow }}}
	mux := http.NewServeMux()
	h.RegisterAt(mux, testCfgPrefix)
	return mock, mux
}

func doReq(t *testing.T, mux *http.ServeMux, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	return w
}

func decodeBody(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
		t.Fatalf("decode body %q: %v", w.Body.String(), err)
	}
	return m
}

func TestHandlerUpsertProviderHappy(t *testing.T) {
	mock, mux := newTestServer(t)
	mock.ExpectExec(regexp.QuoteMeta(providerUpsertSQL)).
		WithArgs("p1", "P1", "openai", "http://a", "openai", 1, cfgTestNow, cfgTestNow).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectQuery(regexp.QuoteMeta(providerGetSQL)).
		WithArgs("p1").
		WillReturnRows(sqlmock.NewRows([]string{"provider_id", "name", "kind", "base_url", "api_style", "enabled", "version", "updated_at"}).
			AddRow("p1", "P1", "openai", "http://a", "openai", 1, 1, cfgTestNow))
	w := doReq(t, mux, http.MethodPost, testCfgPrefix+"/providers", "{\"provider_id\":\"p1\",\"name\":\"P1\",\"kind\":\"openai\",\"base_url\":\"http://a\",\"enabled\":true}")
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	m := decodeBody(t, w)
	if m["provider_id"] != "p1" || m["version"] != float64(1) || m["enabled"] != true {
		t.Fatalf("body: %v", m)
	}
	checkNoResidue(t, mock)
}

func TestHandlerUpsertProviderInvalidBody(t *testing.T) {
	mock, mux := newTestServer(t)
	w := doReq(t, mux, http.MethodPost, testCfgPrefix+"/providers", "not-json")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status=%d", w.Code)
	}
	m := decodeBody(t, w)
	if m["error"].(map[string]any)["code"] != "invalid_request" {
		t.Fatalf("body: %v", m)
	}
	checkNoResidue(t, mock)
}

func TestHandlerUpsertProviderMissingFields(t *testing.T) {
	mock, mux := newTestServer(t)
	w := doReq(t, mux, http.MethodPost, testCfgPrefix+"/providers", "{}")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	checkNoResidue(t, mock)
}

func TestHandlerListProvidersShape(t *testing.T) {
	mock, mux := newTestServer(t)
	mock.ExpectQuery(regexp.QuoteMeta(providerListSQL)).WillReturnRows(providerRows())
	w := doReq(t, mux, http.MethodGet, testCfgPrefix+"/providers", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d", w.Code)
	}
	m := decodeBody(t, w)
	list, ok := m["providers"].([]any)
	if !ok || len(list) != 2 {
		t.Fatalf("body: %v", m)
	}
	first := list[0].(map[string]any)
	for _, k := range []string{"provider_id", "name", "kind", "base_url", "api_style", "enabled", "version"} {
		if _, ok := first[k]; !ok {
			t.Fatalf("missing key %q in %v", k, first)
		}
	}
	checkNoResidue(t, mock)
}

func TestHandlerPolicyMissingDefinitionRejected(t *testing.T) {
	mock, mux := newTestServer(t)
	// No store call expected: the handler must reject before touching SQL.
	w := doReq(t, mux, http.MethodPost, testCfgPrefix+"/policies", "{\"policy_id\":\"pol1\",\"kind\":\"quota\"}")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	m := decodeBody(t, w)
	if m["error"].(map[string]any)["code"] != "invalid_request" {
		t.Fatalf("body: %v", m)
	}
	checkNoResidue(t, mock)
}

func TestHandlerPolicyHappy(t *testing.T) {
	mock, mux := newTestServer(t)
	mock.ExpectExec(regexp.QuoteMeta(policyUpsertSQL)).
		WithArgs("pol1", "quota", "team", []byte("{}"), cfgTestNow).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectQuery(regexp.QuoteMeta(policyGetSQL)).
		WithArgs("pol1").
		WillReturnRows(sqlmock.NewRows([]string{"policy_id", "kind", "scope", "definition_json", "version"}).
			AddRow("pol1", "quota", "team", []byte("{}"), 1))
	w := doReq(t, mux, http.MethodPost, testCfgPrefix+"/policies", "{\"policy_id\":\"pol1\",\"kind\":\"quota\",\"scope\":\"team\",\"definition\":{}}")
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	m := decodeBody(t, w)
	if m["policy_id"] != "pol1" || m["version"] != float64(1) {
		t.Fatalf("body: %v", m)
	}
	checkNoResidue(t, mock)
}

func TestHandlerRuntimeDefaultMissingValueRejected(t *testing.T) {
	mock, mux := newTestServer(t)
	w := doReq(t, mux, http.MethodPost, testCfgPrefix+"/runtime/defaults", "{\"name\":\"n\"}")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	checkNoResidue(t, mock)
}

func TestHandlerRuntimeSurfaceMissingDefinitionRejected(t *testing.T) {
	mock, mux := newTestServer(t)
	w := doReq(t, mux, http.MethodPost, testCfgPrefix+"/runtime/surfaces", "{\"runtime\":\"rt\",\"name\":\"n\"}")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	checkNoResidue(t, mock)
}

func TestHandlerChannelMissingDefinitionRejected(t *testing.T) {
	mock, mux := newTestServer(t)
	w := doReq(t, mux, http.MethodPost, testCfgPrefix+"/channels", "{\"channel_id\":\"c1\",\"kind\":\"im\",\"name\":\"Im\"}")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	checkNoResidue(t, mock)
}

func TestHandlerRuntimeSurfaceHappy(t *testing.T) {
	mock, mux := newTestServer(t)
	mock.ExpectExec(regexp.QuoteMeta(surfaceUpsertSQL)).
		WithArgs("rt", "n", []byte("{\"a\":1}"), cfgTestNow).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectQuery(regexp.QuoteMeta(surfaceGetSQL)).
		WithArgs("rt", "n").
		WillReturnRows(sqlmock.NewRows([]string{"runtime", "name", "definition_json", "version"}).
			AddRow("rt", "n", []byte("{\"a\":1}"), 1))
	w := doReq(t, mux, http.MethodPost, testCfgPrefix+"/runtime/surfaces", "{\"runtime\":\"rt\",\"name\":\"n\",\"definition\":{\"a\":1}}")
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	checkNoResidue(t, mock)
}

func TestHandlerModulePinHappy(t *testing.T) {
	mock, mux := newTestServer(t)
	mock.ExpectExec(regexp.QuoteMeta(pinUpsertSQL)).
		WithArgs("mf", "1.0", "stable", 1, cfgTestNow).
		WillReturnResult(sqlmock.NewResult(1, 1))
	w := doReq(t, mux, http.MethodPost, testCfgPrefix+"/module-pins", "{\"module\":\"mf\",\"version\":\"1.0\",\"enabled\":true}")
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	m := decodeBody(t, w)
	if m["module"] != "mf" || m["channel"] != "stable" {
		t.Fatalf("body: %v", m)
	}
	checkNoResidue(t, mock)
}

func TestHandlerFeatureWithoutValueStoresNull(t *testing.T) {
	mock, mux := newTestServer(t)
	// "value" absent -> hasValue=false -> NULL column.
	mock.ExpectExec(regexp.QuoteMeta(featureUpsertSQL)).
		WithArgs("f2", 0, nil, cfgTestNow).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectQuery(regexp.QuoteMeta(featureGetSQL)).
		WithArgs("f2").
		WillReturnRows(sqlmock.NewRows([]string{"name", "enabled", "value_json", "version"}).
			AddRow("f2", 0, nil, 1))
	w := doReq(t, mux, http.MethodPost, testCfgPrefix+"/features", "{\"name\":\"f2\"}")
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	m := decodeBody(t, w)
	if m["name"] != "f2" {
		t.Fatalf("body: %v", m)
	}
	checkNoResidue(t, mock)
}

func TestHandlerListFeaturesShape(t *testing.T) {
	mock, mux := newTestServer(t)
	mock.ExpectQuery(regexp.QuoteMeta(featureListSQL)).
		WillReturnRows(sqlmock.NewRows([]string{"name", "enabled", "value_json", "version"}).
			AddRow("f1", 1, []byte("1"), 1))
	w := doReq(t, mux, http.MethodGet, testCfgPrefix+"/features", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d", w.Code)
	}
	m := decodeBody(t, w)
	list, ok := m["features"].([]any)
	if !ok || len(list) != 1 {
		t.Fatalf("body: %v", m)
	}
	first := list[0].(map[string]any)
	for _, k := range []string{"name", "enabled", "version"} {
		if _, ok := first[k]; !ok {
			t.Fatalf("missing key %q in %v", k, first)
		}
	}
	checkNoResidue(t, mock)
}

func TestHandlerListQueryParamsReachStore(t *testing.T) {
	mock, mux := newTestServer(t)
	// provider_id filter must reach the store (SQL shape proves it).
	mock.ExpectQuery(regexp.QuoteMeta(routeListProviderSQL)).WithArgs("p9").WillReturnRows(routeRows())
	w := doReq(t, mux, http.MethodGet, testCfgPrefix+"/routes?provider_id=p9", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	mock.ExpectQuery(regexp.QuoteMeta(grantListBothSQL)).WithArgs("worker", "w9").WillReturnRows(grantRows())
	w = doReq(t, mux, http.MethodGet, testCfgPrefix+"/grants?subject_type=worker&subject_id=w9", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	checkNoResidue(t, mock)
}
