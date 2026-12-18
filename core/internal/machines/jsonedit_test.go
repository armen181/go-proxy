package machines

import (
	"encoding/json"
	"reflect"
	"testing"
)

func mustParse(t *testing.T, b []byte) {
	t.Helper()
	if !json.Valid(b) {
		t.Fatalf("result is not valid JSON:\n%s", b)
	}
}

func TestRemoveJSONMemberMiddleFirstLast(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "first",
			raw:  "{\n  \"provider\": {\n    \"goproxy\": {\"models\": {}},\n    \"other\": {}\n  },\n  \"model\": \"x\"\n}\n",
			want: "{\n  \"provider\": {\n    \"other\": {}\n  },\n  \"model\": \"x\"\n}\n",
		},
		{
			name: "middle",
			raw:  `{"provider":{"a":{},"goproxy":{"models":{}},"b":{}}}`,
			want: `{"provider":{"a":{},"b":{}}}`,
		},
		{
			name: "last",
			raw:  "{\"provider\": {\"a\": {},\n  \"goproxy\": {\"models\": {\"m\": {}}}\n}}",
			want: "{\"provider\": {\"a\": {}\n}}",
		},
		{
			name: "only",
			raw:  "{\n  \"provider\": {\n    \"goproxy\": {\"models\": {}}\n  }\n}\n",
			want: "{\n  \"provider\": {}\n}\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, removed, err := RemoveJSONMember([]byte(tt.raw), "provider", "goproxy")
			if err != nil {
				t.Fatal(err)
			}
			if !removed {
				t.Fatal("removed = false")
			}
			mustParse(t, out)
			if string(out) != tt.want {
				t.Errorf("out = %q\nwant  %q", out, tt.want)
			}
		})
	}
}

func TestRemoveJSONMemberTopLevel(t *testing.T) {
	raw := `{"a": 1, "goproxy": {"x": [1, 2]}, "b": "2"}`
	out, removed, err := RemoveJSONMember([]byte(raw), "goproxy")
	if err != nil || !removed {
		t.Fatalf("removed=%v err=%v", removed, err)
	}
	if string(out) != `{"a": 1, "b": "2"}` {
		t.Errorf("out = %s", out)
	}
}

func TestRemoveJSONMemberAbsent(t *testing.T) {
	for _, raw := range []string{
		`{"provider": {"other": {}}}`,
		`{"provider": "not an object"}`,
		`{}`,
	} {
		out, removed, err := RemoveJSONMember([]byte(raw), "provider", "goproxy")
		if err != nil {
			t.Fatalf("%s: err %v", raw, err)
		}
		if removed {
			t.Errorf("%s: removed = true", raw)
		}
		if string(out) != raw {
			t.Errorf("%s: bytes changed to %s", raw, out)
		}
	}
}

func TestRemoveJSONMemberInvalid(t *testing.T) {
	for _, raw := range []string{``, `{"provider": {`, `{"a": 1,}`, `[1, 2]`, `// comment only`} {
		if _, _, err := RemoveJSONMember([]byte(raw), "provider", "goproxy"); err == nil {
			t.Errorf("%q: no error", raw)
		}
	}
	if _, _, err := RemoveJSONMember([]byte(`{}`)); err == nil {
		t.Error("empty path: no error")
	}
}

func TestRemoveJSONMemberKeepsEscapedKeys(t *testing.T) {
	raw := `{"we\"ird": {"x": "}{,"}, "goproxy": {}}`
	out, removed, err := RemoveJSONMember([]byte(raw), "goproxy")
	if err != nil || !removed {
		t.Fatalf("removed=%v err=%v", removed, err)
	}
	if string(out) != `{"we\"ird": {"x": "}{,"}}` {
		t.Errorf("out = %s", out)
	}
}

func TestGoproxyModelIDsJSONAndJSONC(t *testing.T) {
	jsonRaw := []byte(`{
  "provider": {
    "goproxy": {"models": {"zeta": {}, "alpha": {}, "zeta": {}}},
    "other": {"models": {"nope": {}}}
  }
}`)
	want := []string{"alpha", "zeta"}
	if got := GoproxyModelIDs(jsonRaw, false); !reflect.DeepEqual(got, want) {
		t.Errorf("json ids = %v, want %v", got, want)
	}

	jsonc := []byte(`{
  // a comment with "quotes" and {braces}
  "provider": {
    /* block
       comment */
    "goproxy": {
      "models": {
        "http://not-a-comment": {}, // trailing
        "beta": {}
      }
    }
  }
}`)
	if got := GoproxyModelIDs(jsonc, true); !reflect.DeepEqual(got, []string{"beta", "http://not-a-comment"}) {
		t.Errorf("jsonc ids = %v", got)
	}
	// Plain JSON parsing rejects comments, so the jsonc flag matters.
	if got := GoproxyModelIDs(jsonc, false); got != nil {
		t.Errorf("comments without jsonc flag = %v, want nil", got)
	}
}

func TestGoproxyModelIDsNilOnProblems(t *testing.T) {
	cases := []string{
		``,
		`{`,
		`{"provider": {"goproxy": {}}}`,
		`{"provider": {"goproxy": {"models": ["a"]}}}`,
		`{"provider": {"other": {"models": {"a": {}}}}}`,
		`{"provider": "x"}`,
	}
	for _, c := range cases {
		if got := GoproxyModelIDs([]byte(c), false); got != nil {
			t.Errorf("%q: ids = %v, want nil", c, got)
		}
	}
	if got := GoproxyModelIDs([]byte(`{"x": "/* not closed`), true); got != nil {
		t.Errorf("unterminated comment-like text: %v", got)
	}
}

func TestSetJSONValueNested(t *testing.T) {
	server := []byte(`{"type":"remote"}`)
	for _, tc := range []struct {
		name, in, want string
		changed        bool
	}{
		{
			name:    "creates the missing objects at the top, keeps the rest",
			in:      "{\n  \"model\": \"goproxy/x\"\n}\n",
			want:    "{\n  \"mcp\": {\"servers\": {\"goproxy-pcs\": {\"type\":\"remote\"}}},\n  \"model\": \"goproxy/x\"\n}\n",
			changed: true,
		},
		{
			name:    "adds a server next to the owner's own",
			in:      "{\"mcp\": {\"servers\": {\"mine\": {\"type\": \"local\"}}}}",
			want:    "{\"mcp\": {\"servers\": {\n  \"goproxy-pcs\": {\"type\":\"remote\"},\"mine\": {\"type\": \"local\"}}}}",
			changed: true,
		},
		{
			name:    "replaces an older value in place",
			in:      "{\"mcp\":{\"servers\":{\"goproxy-pcs\":{\"type\":\"old\"},\"b\":1}}}",
			want:    "{\"mcp\":{\"servers\":{\"goproxy-pcs\":{\"type\":\"remote\"},\"b\":1}}}",
			changed: true,
		},
		{
			name:    "the same value changes nothing",
			in:      "{\"mcp\":{\"servers\":{\"goproxy-pcs\":{\"type\":\"remote\"}}}}",
			want:    "{\"mcp\":{\"servers\":{\"goproxy-pcs\":{\"type\":\"remote\"}}}}",
			changed: false,
		},
		{
			name:    "an empty document becomes one with the member",
			in:      "{}",
			want:    "{\n  \"mcp\": {\"servers\": {\"goproxy-pcs\": {\"type\":\"remote\"}}}\n}",
			changed: true,
		},
		{
			name:    "comments are kept",
			in:      "{\n  // my settings\n  \"mcp\": { /* none yet */ },\n}\n",
			want:    "{\n  // my settings\n  \"mcp\": {\n  \"servers\": {\"goproxy-pcs\": {\"type\":\"remote\"}} /* none yet */ },\n}\n",
			changed: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, changed, err := SetJSONValue([]byte(tc.in), server, "mcp", "servers", "goproxy-pcs")
			if err != nil {
				t.Fatal(err)
			}
			if string(out) != tc.want || changed != tc.changed {
				t.Errorf("got %q changed=%v\nwant %q changed=%v", out, changed, tc.want, tc.changed)
			}
			if !json.Valid(maskJSONC(out)) {
				t.Errorf("result is not valid JSON(C): %q", out)
			}
		})
	}
}

func TestSetJSONValueRefusesNonObjects(t *testing.T) {
	for _, in := range []string{`{"mcp": true}`, `[1]`, `not json`, `{"mcp":{"servers":"x"}}`} {
		if _, _, err := SetJSONValue([]byte(in), []byte(`1`), "mcp", "servers", "goproxy-pcs"); err == nil {
			t.Errorf("%s: want an error", in)
		}
	}
	if _, _, err := SetJSONValue([]byte(`{}`), []byte(`{bad`), "a"); err == nil {
		t.Error("an invalid value must be refused")
	}
}
