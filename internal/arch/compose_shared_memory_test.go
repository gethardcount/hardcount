package arch

import (
	"os"
	"path/filepath"
	"testing"

	"gopkg.in/yaml.v3"
)

// Postgres has 512 MB of shared memory in both Compose files. Docker gives a
// container 64 MB, and large usage reads at once then fail with "could not
// resize shared memory segment".
func TestCompose_PostgresHasSharedMemory(t *testing.T) {
	for _, path := range []string{"docker-compose.yml", "deploy/compose/docker-compose.yml"} {
		raw, err := os.ReadFile(filepath.Join(repoRoot(t), path))
		if err != nil {
			t.Fatal(err)
		}
		var file struct {
			Services map[string]struct {
				ShmSize string `yaml:"shm_size"`
			} `yaml:"services"`
		}
		if err := yaml.Unmarshal(raw, &file); err != nil {
			t.Fatal(err)
		}
		if got := file.Services["postgres"].ShmSize; got != "512mb" {
			t.Errorf("%s: postgres has shm_size %q, want 512mb", path, got)
		}
	}
}
