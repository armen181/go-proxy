package upstream

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestModelsDecodeV2Catalog(t *testing.T) {
	f, err := os.Open("../../testdata/models_v2.json")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	models, skipped, err := decodeModelList(f, t.Logf)
	if err != nil || skipped != 0 {
		t.Fatalf("err=%v skipped=%d", err, skipped)
	}
	byID := map[string]Model{}
	for _, m := range models {
		byID[m.ID] = m
	}
	if !byID["deepseek-v4.1-flash"].Vision {
		t.Error("deepseek-v4.1-flash must be vision (input has image/*)")
	}
	if byID["deepseek-v4-pro"].Vision {
		t.Error("deepseek-v4-pro is text-only")
	}
	if got := byID["deepseek-v4.1-flash"].ContextLength; got != 1000000 {
		t.Errorf("context=%d", got)
	}
	if got := byID["deepseek-v4.1-flash"].MaxOutput; got != 384000 {
		t.Errorf("maxOutput=%d", got)
	}
}

func TestModelsSkipsBadEntries(t *testing.T) {
	f, err := os.Open("../../testdata/models_v2_bad.json")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	models, skipped, err := decodeModelList(f, t.Logf)
	if err != nil {
		t.Fatalf("err=%v, want nil (only a missing data array is fatal)", err)
	}
	if skipped != 2 {
		t.Fatalf("skipped=%d, want 2 (bare number and missing id)", skipped)
	}
	var ids []string
	for _, m := range models {
		ids = append(ids, m.ID)
		if m.ID == "bad-mod" && m.Vision {
			t.Error("bad-mod has a non-object modalities value: Vision must be false")
		}
	}
	if strings.Join(ids, ",") != "ok-1,bad-mod" {
		t.Fatalf("ids=%v, want [ok-1 bad-mod]", ids)
	}
}

func TestModelsLegacyShapes(t *testing.T) {
	body := `{"data":[
{"id":"a","vision":true},
{"id":"b","input_modalities":["text","image"]},
{"id":"c","modalities":["image"]},
{"id":"d","modalities":["text"]}
]}`
	models, skipped, err := decodeModelList(strings.NewReader(body), t.Logf)
	if err != nil || skipped != 0 {
		t.Fatalf("err=%v skipped=%d", err, skipped)
	}
	want := map[string]bool{"a": true, "b": true, "c": true, "d": false}
	for _, m := range models {
		if m.Vision != want[m.ID] {
			t.Errorf("%s Vision=%v, want %v", m.ID, m.Vision, want[m.ID])
		}
	}
}

func TestModelsDecodeFailsWithoutDataArray(t *testing.T) {
	if _, _, err := decodeModelList(strings.NewReader(`{"object":"list"}`), t.Logf); err == nil {
		t.Fatal("want error when the envelope has no data array")
	}
}

func TestModelsForceKeepsCacheWhenEmpty(t *testing.T) {
	calls := 0
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, _ *http.Request) {
		calls++
		if calls == 1 {
			_, _ = w.Write([]byte(`{"data":[{"id":"keep-me"}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":[]}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	c := New(srv.URL)
	if _, err := c.ModelsForce(context.Background()); err != nil {
		t.Fatal(err)
	}
	got, err := c.ModelsForce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != "keep-me" {
		t.Fatalf("empty refresh replaced a non-empty cache: %+v", got)
	}
}
