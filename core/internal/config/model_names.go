package config

import (
	"strings"
	"sync"
)

// ModelName is one model in a provider's list: the id its API takes, and the
// build it says this id stands for ("" when it does not say).
type ModelName struct{ ID, Canonical string }

// modelNames answers "which id does this provider use for that model".
type modelNames struct {
	byID, byBuild, byPlain map[string]string // key -> id
}

var (
	modelNamesMu sync.RWMutex
	modelNamesOf = map[ProviderKind]*modelNames{}
)

// SetModelNames installs the list of models a provider serves (nil: not
// known). The catalog stores call it whenever a list was read.
func SetModelNames(p ProviderKind, list []ModelName) {
	var n *modelNames
	if len(list) > 0 {
		n = &modelNames{byID: map[string]string{}, byBuild: map[string]string{}, byPlain: map[string]string{}}
		for _, m := range list {
			n.byID[bareModelKey(m.ID)] = m.ID
			if m.Canonical != "" {
				n.byBuild[bareModelKey(m.Canonical)] = m.ID
			}
			plain := bareModelKey(PlainModelName(m.ID))
			if have, ok := n.byPlain[plain]; !ok || m.ID > have { // the newest build
				n.byPlain[plain] = m.ID
			}
		}
	}
	modelNamesMu.Lock()
	defer modelNamesMu.Unlock()
	modelNamesOf[p] = n
}

// ModelIDOn returns the id under which a provider serves a model that a client
// may have named in another provider's way: "zai-org/GLM-5.2" is "glm-5.2" on
// OpenCode Go, and "…-flash-1214" is the plain id where that is this build. A
// provider that has only another build of the model serves that one. known is
// false while the provider's list was not read.
func ModelIDOn(p ProviderKind, model string) (id string, has, known bool) {
	modelNamesMu.RLock()
	n := modelNamesOf[p]
	modelNamesMu.RUnlock()
	if n == nil {
		return "", false, false
	}
	key, plain := bareModelKey(model), bareModelKey(PlainModelName(model))
	for _, try := range []struct {
		in  map[string]string
		key string
	}{{n.byID, key}, {n.byBuild, key}, {n.byID, plain}, {n.byPlain, plain}} {
		if id, ok := try.in[try.key]; ok && try.key != "" {
			return id, true, true
		}
	}
	return "", false, true
}

// PlainModelName drops the build date (month and day) at the end of a model
// id: "deepseek-v4.1-flash-1214" is a build of "deepseek-v4.1-flash".
func PlainModelName(id string) string {
	i := len(id) - 5
	if i <= 0 || id[i] != '-' {
		return id
	}
	for _, c := range id[i+1:] {
		if c < '0' || c > '9' {
			return id
		}
	}
	if mmdd := id[i+1:]; mmdd < "0101" || mmdd > "1231" || mmdd[2:] < "01" || mmdd[2:] > "31" {
		return id
	}
	return id[:i]
}

// ModelKey is a model's identity across providers and builds:
// "zai-org/GLM-5.2" and "glm-5.2" are one model, and so are a plain id and its
// dated build.
func ModelKey(id string) string { return bareModelKey(PlainModelName(id)) }

// bareModelKey is a model's identity across providers: without the vendor
// prefix, in lower case, letters and digits only.
func bareModelKey(id string) string {
	id = id[strings.LastIndexByte(id, '/')+1:]
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'A' && r <= 'Z':
			return r + 'a' - 'A'
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			return r
		}
		return -1
	}, id)
}
