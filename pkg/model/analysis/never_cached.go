package analysis

// GetNeverCachedKeyTypes returns the key types of functions whose
// values are never stored in the evaluation cache, and the key types
// of functions that are not pure, as declared in computer.json.
// Whether the former are actually never cached is configured.
func (baseComputerFactory[TReference, TMetadata]) GetNeverCachedKeyTypes() ([]string, map[string]string) {
	return NeverCachedKeyTypes, ImpureKeyTypes
}
