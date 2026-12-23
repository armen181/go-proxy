package config

import (
	"errors"
	"sync"
)

// Facts is what the proxy needs to know about one model on one provider. Zero
// values mean "unknown"; the merge in FactsFor fills unknown fields from the
// next layer (live catalog, then provider builtin, then the static tables).
type Facts struct {
	ContextWindow, InputLimit, MaxOutput int
	Vision                               *bool // nil = unknown
	Protocols                            []ModelProtocol
	Unsupported                          bool // only non-proxyable APIs (generate-content, systemone, embeddings)
	Efforts                              []string
	Source                               string // "live:<provider>@<RFC3339>" | "live" | "builtin"
}

// FactsSource resolves facts for a model id (vendor prefix and case are
// normalized by the source).
type FactsSource interface {
	Facts(model string) (Facts, bool)
}

// ErrUnsupportedProtocol means a model is served only over APIs the proxy
// cannot carry (for example Gemini generate-content).
var ErrUnsupportedProtocol = errors.New("model is not served over a proxyable protocol")

var (
	factsMu      sync.RWMutex
	liveFacts    = map[ProviderKind]FactsSource{}
	builtinFacts = map[ProviderKind]FactsSource{}
)

// SetLiveFacts installs (or, with nil, removes) the live facts source of one
// provider. It is called by the catalog stores on every successful refresh.
func SetLiveFacts(p ProviderKind, s FactsSource) {
	factsMu.Lock()
	defer factsMu.Unlock()
	if s == nil {
		delete(liveFacts, p)
		return
	}
	liveFacts[p] = s
}

// SetBuiltinFacts installs a provider-specific builtin layer that sits between
// the live catalog and the shared static tables (for example the Command Code
// GOAT catalog). nil removes it.
func SetBuiltinFacts(p ProviderKind, s FactsSource) {
	factsMu.Lock()
	defer factsMu.Unlock()
	if s == nil {
		delete(builtinFacts, p)
		return
	}
	builtinFacts[p] = s
}

// FactsFor returns the merged facts for a model on one provider: live catalog
// first, then the provider builtin layer, then the static tables. Each field
// is taken from the first layer that knows it.
func FactsFor(p ProviderKind, model string) Facts {
	factsMu.RLock()
	live, hasLive := liveFacts[p]
	bi, hasBI := builtinFacts[p]
	factsMu.RUnlock()

	// The provider may list the model under another name (ModelIDOn).
	id, has, _ := ModelIDOn(p, model)
	in := func(s FactsSource) (Facts, bool) {
		f, ok := s.Facts(model)
		if !ok && has {
			f, ok = s.Facts(id)
		}
		return f, ok
	}
	var out Facts
	if hasLive {
		if f, ok := in(live); ok {
			out = f
			if out.Source == "" {
				out.Source = "live"
			}
		}
	}
	if hasBI {
		if f, ok := in(bi); ok {
			mergeFacts(&out, f, "builtin")
		}
	}
	mergeFacts(&out, staticFacts(model), "builtin")
	return out
}

// CanChat reports whether GoProxy can hold a conversation with a model of a
// provider: not with embedding or decision models, or one that is served only
// over an API GoProxy does not speak.
func CanChat(p ProviderKind, model string) bool {
	if _, has, known := ModelIDOn(p, model); known {
		return has
	}
	return !FactsFor(p, model).Unsupported
}

// VisionCapable reports whether a model on one provider accepts image input.
func VisionCapable(p ProviderKind, model string) bool {
	v := FactsFor(p, model).Vision
	return v != nil && *v
}

// ProtocolFor picks the upstream protocol for a request that arrived on
// clientPath. When the client's protocol is one the model serves, it is
// returned unchanged (forwarded as-is). Otherwise the model's first (recommended)
// protocol is returned and the caller translates. Models with no protocol
// information keep the legacy default, ProtocolChat. A model served only over
// non-proxyable APIs yields ErrUnsupportedProtocol.
func ProtocolFor(p ProviderKind, model, clientPath string) (ModelProtocol, error) {
	f := FactsFor(p, model)
	if len(f.Protocols) == 0 {
		if f.Unsupported {
			return "", ErrUnsupportedProtocol
		}
		return ProtocolChat, nil
	}
	if want := ProtocolForPath(clientPath); want != "" {
		for _, sp := range f.Protocols {
			if sp == want {
				return want, nil
			}
		}
	}
	return f.Protocols[0], nil
}

// ProtocolForPath maps a proxy endpoint to the protocol it speaks. It returns
// "" for paths that are not inference endpoints.
func ProtocolForPath(path string) ModelProtocol {
	switch path {
	case "/v1/chat/completions":
		return ProtocolChat
	case "/v1/responses":
		return ProtocolResponses
	case "/v1/messages":
		return ProtocolMessages
	}
	return ""
}

// ProtocolForAPI maps an upstream catalog "api" key to a proxyable protocol.
// Unknown keys (generate-content, systemone, embeddings, ...) report false.
func ProtocolForAPI(key string) (ModelProtocol, bool) {
	switch key {
	case "chat-completions":
		return ProtocolChat, true
	case "responses":
		return ProtocolResponses, true
	case "messages":
		return ProtocolMessages, true
	}
	return "", false
}

// mergeFacts fills the unknown fields of dst from src. The source label is set
// only when dst has none yet.
func mergeFacts(dst *Facts, src Facts, label string) {
	if dst.ContextWindow == 0 {
		dst.ContextWindow = src.ContextWindow
	}
	if dst.InputLimit == 0 {
		dst.InputLimit = src.InputLimit
	}
	if dst.MaxOutput == 0 {
		dst.MaxOutput = src.MaxOutput
	}
	if dst.Vision == nil {
		dst.Vision = src.Vision
	}
	if len(dst.Protocols) == 0 {
		dst.Protocols = src.Protocols
		dst.Unsupported = dst.Unsupported || src.Unsupported
	}
	if len(dst.Efforts) == 0 {
		dst.Efforts = src.Efforts
	}
	if dst.Source == "" && (src.ContextWindow > 0 || src.Vision != nil || len(src.Protocols) > 0) {
		dst.Source = label
	}
}

// staticFacts is the hard-coded fallback used when no catalog is available
// (offline, first boot). It is the same for every provider.
func staticFacts(model string) Facts {
	var f Facts
	if w := ContextWindowFor(model); w > 0 {
		f.ContextWindow = w
	}
	if ModelVision(model) {
		v := true
		f.Vision = &v
	}
	if p, ok := DefaultModelProtocols()[modelKey(model)]; ok {
		f.Protocols = []ModelProtocol{p}
	}
	return f
}

// ProtocolOf is the display protocol of a model on one provider: the
// recommended protocol, or "" when the model is served only over
// non-proxyable APIs.
func ProtocolOf(p ProviderKind, model string) ModelProtocol {
	proto, err := ProtocolFor(p, model, "")
	if err != nil {
		return ""
	}
	return proto
}
