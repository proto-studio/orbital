package nodejs

import (
	"encoding/json"
	"os"
	"os/exec"
	"reflect"
	"testing"

	"proto.zip/studio/orbital/pkg/runtime"
)

// UTF-8 decodes as in Node, malformed input included, whatever kind of view holds the bytes.
// testdata/utf8_decode.node.json holds Node v20.18.1's output, regenerated with
//
//	ORBITAL_CAPTURE_NODE=1 go test ./pkg/nodejs -run TestUTF8DecodeMatchesNode
func TestUTF8DecodeMatchesNode(t *testing.T) {
	const script = "testdata/utf8_decode.js"
	const expectedPath = "testdata/utf8_decode.node.json"
	if captureFromNode(t) {
		output, err := exec.Command("node", script).Output()
		if err != nil {
			t.Fatal(err)
		}
		var got map[string]any
		if err := json.Unmarshal(output, &got); err != nil {
			t.Fatal(err)
		}
		writeExpected(t, expectedPath, got)
		return
	}
	source, err := os.ReadFile(script)
	if err != nil {
		t.Fatal(err)
	}
	compareTo(t, "", runJS(t, &runtime.Config{}, string(source)), readExpected(t, expectedPath))
}

// compareTo reports each leaf where got and want differ, by its path.
func compareTo(t *testing.T, path string, got, want any) {
	t.Helper()
	g, gotMap := got.(map[string]any)
	w, wantMap := want.(map[string]any)
	if !gotMap || !wantMap {
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: got %v, want %v", path, got, want)
		}
		return
	}
	for key := range w {
		compareTo(t, path+"/"+key, g[key], w[key])
	}
	for key := range g {
		if _, ok := w[key]; !ok {
			t.Errorf("%s/%s isn't in Node's output", path, key)
		}
	}
}

// Text decodes in a heap a few times its size, where a string built one character at a time
// takes about 20 times its size.
func TestUTF8DecodeInASmallHeap(t *testing.T) {
	for name, decode := range map[string]string{
		"TextDecoder":     `new TextDecoder().decode(bytes)`,
		"Buffer.toString": `Buffer.from(bytes.buffer).toString('utf8')`,
		"Response.text":   `await new Response(bytes).text()`,
		"Response.json":   `await new Response(bytes).json()`,
	} {
		t.Run(name, func(t *testing.T) {
			inst := newBudgeted(t, nil, 48*mib)
			got := runIn(t, inst, `(async () => {
	const bytes = new Uint8Array(4 * 1024 * 1024).fill(120);
	bytes[0] = bytes[bytes.length - 1] = 34; // a quoted string, for json()
	const text = `+decode+`;
	done({ length: text.length });
})();`)
			want := float64(4 * mib)
			if name == "Response.json" {
				want -= 2
			}
			if got["length"] != want {
				t.Errorf("decoded %v characters, want %v", got["length"], want)
			}
		})
	}
}
