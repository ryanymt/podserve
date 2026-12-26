package profile

// pooling.go reads an embedding model's Pooling module from Model.Modules (v0.5, P07 T2, spine): the settings
// engine decides whether podserve serves it, the Hub client reads its settings, and the fetch copies them, all
// three from here (docs/design/profile.md "Pooling").

import "regexp"

// PoolingTypes are the module types vLLM v0.32.0 reads pooling settings from, exactly
// (vllm/transformers_utils/config.py).
var PoolingTypes = []string{
	"sentence_transformers.models.Pooling",
	"sentence_transformers.sentence_transformer.modules.pooling.Pooling",
}

// moduleFolder is a folder name podserve reads from: one, at the repository's top, that can't climb out.
var moduleFolder = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]*$`)

// PoolingModule is the first Pooling module of modules, the one vLLM reads; false when there is none.
func PoolingModule(modules []Module) (Module, bool) {
	for _, m := range modules {
		for _, t := range PoolingTypes {
			if m.Type == t {
				return m, true
			}
		}
	}
	return Module{}, false
}

// ConfigFile is the name of the module's settings, FOLDER/config.json, or "" when its path isn't one plain
// folder ("", "..", "/etc", "a/b"): such a file is never requested, copied or named in a Job.
func (m Module) ConfigFile() string {
	if !moduleFolder.MatchString(m.Path) {
		return ""
	}
	return m.Path + "/config.json"
}
