package native

import (
	"fmt"
	"testing"
)

func TestConcurrentImportsKeepBothPublications(t *testing.T) {
	t.Parallel()

	store, err := Open(t.TempDir(), "", true)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	type fixture struct {
		path       string
		repository string
		label      string
	}

	labels := []string{"first", "second"}
	fixtures := make([]fixture, 0, len(labels))

	for _, name := range labels {
		fixtures = append(fixtures, fixture{
			path:       scratchLayoutWithLabel(t, name),
			repository: "registry.example/test/" + name,
			label:      name,
		})
	}

	ready := make(chan struct{}, len(fixtures))
	results := make(chan error, len(fixtures))

	store.mu.Lock()
	for _, image := range fixtures {
		go func() {
			arrived := false
			defer func() {
				if !arrived {
					ready <- struct{}{}
				}
			}()

			_, err := store.importImages(t.Context(), image.path, image.repository, func() {
				arrived = true

				ready <- struct{}{}
			})
			if err != nil {
				err = fmt.Errorf("import %s: %w", image.repository, err)
			}

			results <- err
		}()
	}

	for range fixtures {
		<-ready
	}
	store.mu.Unlock()

	for range fixtures {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}

	for _, expected := range fixtures {
		image, err := store.ImageStatus(t.Context(), expected.repository+":test")
		if err != nil || image.Config.Config.Labels["fixture"] != expected.label {
			t.Fatalf("concurrent import lost %s: %v", expected.repository, err)
		}
	}
}
