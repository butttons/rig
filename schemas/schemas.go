package schemas

import (
	_ "embed"
	"fmt"
	"sort"
)

//go:embed config.schema.json
var ConfigSchema []byte

//go:embed pack.schema.json
var PackSchema []byte

//go:embed flow.schema.json
var FlowSchema []byte

var registry = map[string][]byte{
	"config": ConfigSchema,
	"pack":   PackSchema,
	"flow":   FlowSchema,
}

// Get returns the embedded JSON Schema bytes for config, pack, or flow.
func Get(name string) ([]byte, error) {
	b, ok := registry[name]
	if !ok {
		return nil, fmt.Errorf("unknown schema %q (valid: config, pack, flow)", name)
	}
	return b, nil
}

// Names returns the sorted list of available schema names.
func Names() []string {
	out := make([]string, 0, len(registry))
	for k := range registry {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
