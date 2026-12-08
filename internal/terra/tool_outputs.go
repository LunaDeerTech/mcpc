package terra

import (
	"slices"

	"github.com/LunaDeerTech/mcpc/internal/protocol"
	"github.com/google/jsonschema-go/jsonschema"
)

// These results are objects with stable wire types. Other tools can return arrays
// or variant results, so their existing structured content stays unconstrained.
var projectToolOutputs = map[string]*jsonschema.Schema{
	"list_mounts":   toolOutput[toolMountList](),
	"read_file":     toolOutput[protocol.FileResult](),
	"run_command":   toolOutput[protocol.CommandResult](),
	"start_process": toolOutput[protocol.ProcessInfo](),
	"http_fetch":    toolOutput[protocol.HTTPResult]("returned_bytes"),
}

// Older Lunas can omit fields added in later releases. Newer Lunas can send
// additional fields without forcing Terra to upgrade at the same time.
func toolOutput[T any](optional ...string) *jsonschema.Schema {
	schema, err := jsonschema.For[T](nil)
	if err != nil {
		panic(err)
	}
	schema.AdditionalProperties = nil
	schema.Required = slices.DeleteFunc(schema.Required, func(name string) bool {
		return slices.Contains(optional, name)
	})
	return schema
}
