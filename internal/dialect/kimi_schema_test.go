package dialect

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestKimiToolSchemaAddsOnlyUnambiguousTypes(t *testing.T) {
	raw := json.RawMessage(`{"properties":{"kind":{"enum":["text","image"]},"other":{"enum":[1,null]},"scalar":{"const":false},"mixed":{"enum":[1,"two"]},"known":{"type":"number","enum":[1]},"array":{"items":[{"enum":[1,1.5]}]}},"examples":[{"enum":["untouched"]}]}`)
	result := string(KimiToolSchema(raw))
	for _, expected := range []string{`"kind":{"enum":["text","image"],"type":"string"}`, `"other":{"enum":[1,null],"type":["integer","null"]}`, `"scalar":{"const":false,"type":"boolean"}`, `"mixed":{"enum":[1,"two"]}`, `"known":{"type":"number","enum":[1]}`, `"items":[{"enum":[1,1.5],"type":"number"}]`, `"examples":[{"enum":["untouched"]}]`} {
		if !strings.Contains(result, expected) {
			t.Errorf("missing %s in %s", expected, result)
		}
	}
}
