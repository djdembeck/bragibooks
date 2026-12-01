package audio

// FileIdentity is a durable encoding of a native regular-file identity.
type FileIdentity struct {
	Low    uint64 `json:"low"`
	High   uint64 `json:"high"`
	Volume int64  `json:"volume,omitempty"`
}

// Equal reports whether two persisted file identities match.
func (id FileIdentity) Equal(other FileIdentity) bool {
	return id.Low == other.Low && id.High == other.High && id.Volume == other.Volume
}
