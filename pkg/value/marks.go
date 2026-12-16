package value

// MarkSensitive returns v marked as sensitive. Sensitive values are
// redacted wherever fleetrd shows or records them, and the mark survives
// encoding.
func (v Value) MarkSensitive() Value {
	v.sensitive = true
	return v
}

// IsSensitive reports whether v itself is marked sensitive. A value can
// also contain sensitive values without being marked; see
// ContainsSensitive.
func (v Value) IsSensitive() bool { return v.sensitive }

// ContainsSensitive reports whether v or any value inside it is marked
// sensitive.
func (v Value) ContainsSensitive() bool {
	if v.sensitive {
		return true
	}
	if v.state != stateKnown {
		return false
	}
	switch p := v.v.(type) {
	case []Value:
		for _, e := range p {
			if e.ContainsSensitive() {
				return true
			}
		}
	case map[string]Value:
		for _, e := range p {
			if e.ContainsSensitive() {
				return true
			}
		}
	}
	return false
}

// Unmark returns v without its own sensitive mark. Values inside v keep
// theirs.
func (v Value) Unmark() Value {
	v.sensitive = false
	return v
}

// UnmarkDeep returns v with every sensitive mark removed, at every depth.
func (v Value) UnmarkDeep() Value {
	if !v.ContainsSensitive() {
		return v
	}
	v.sensitive = false
	if v.state != stateKnown {
		return v
	}
	switch p := v.v.(type) {
	case []Value:
		out := make([]Value, len(p))
		for i, e := range p {
			out[i] = e.UnmarkDeep()
		}
		v.v = out
	case map[string]Value:
		out := make(map[string]Value, len(p))
		for k, e := range p {
			out[k] = e.UnmarkDeep()
		}
		v.v = out
	}
	return v
}
