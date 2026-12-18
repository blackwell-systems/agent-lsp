package config

// BuiltinExtensionsForTest returns, per language, every extension the two
// built-in server tables route to that language's server: the table behind
// language:command arguments and the auto-detection table.
func BuiltinExtensionsForTest() map[string][]string {
	out := make(map[string][]string)
	for lang, exts := range extensionMap {
		out[lang] = append(out[lang], exts...)
	}
	for lang, spec := range knownServers {
		out[lang] = append(out[lang], spec.Extensions...)
	}
	return out
}
