// Helpers that were only referenced from tests. They were removed from the
// production code by the Task 37 dead-code sweep and kept here so the
// package's tests keep compiling.

package config

// ProtocolForModel returns the upstream protocol for a model ID, defaulting
// to "chat" for unknown / uncatalogued models.
func ProtocolForModel(m string) ModelProtocol {
	if p, ok := builtinModelProtocols[m]; ok {
		return p
	}
	return ProtocolChat
}

// Enabled reports whether this Redactor has any work to do.
func (r *Redactor) Enabled() bool {
	return r != nil && len(r.patterns) > 0
}
