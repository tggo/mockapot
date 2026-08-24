package stub

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A hand-edited file with a bad rule must fail Open and name the file.
func TestOpenValidatesFiles(t *testing.T) {
	cases := map[string]string{
		"chaos": `{"request":{"method":"GET","urlPath":"/a"},"response":{"status":200,"chaos":[{"rate":0.7,"status":429},{"rate":0.6,"status":503}]}}`,
		"delay": `{"request":{"method":"GET","urlPath":"/a"},"response":{"status":200,"delayDistribution":{"type":"lognormal","median":-5}}}`,
		"regex": `{"request":{"method":"GET","urlPattern":"/a(["},"response":{"status":200}}`,
		"many":  `{"mappings":[{"request":{"method":"GET","urlPath":"/ok"},"response":{"status":200}},{"request":{"method":"GET","urlPath":"/b"},"response":{"status":200,"chaos":[{"rate":2,"status":500}]}}]}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			os.MkdirAll(filepath.Join(dir, "mappings"), 0o755)
			os.WriteFile(filepath.Join(dir, "mappings", name+".json"), []byte(body), 0o644)
			_, err := Open(dir)
			if err == nil || !strings.Contains(err.Error(), name+".json") {
				t.Fatalf("want an error naming %s.json, got %v", name, err)
			}
		})
	}
}
