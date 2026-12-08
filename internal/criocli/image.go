package criocli

import (
	"errors"
	"fmt"

	"github.com/urfave/cli/v2"

	"github.com/cri-o/cri-o/pkg/config"
)

var ImageCommand = &cli.Command{
	Name:  "image",
	Usage: "Manage images in CRI-O storage",
	Subcommands: []*cli.Command{
		{
			Name:      "import",
			Usage:     "Import images from a single-platform OCI layout directory or tar archive into native storage",
			ArgsUsage: "OCI-LAYOUT",
			Flags: []cli.Flag{
				&cli.StringFlag{
					Name:  "backend",
					Usage: "Import into the native store even when the daemon uses legacy storage",
				},
				&cli.StringFlag{
					Name:  "store",
					Usage: "Build a separate native image store for read-only use",
				},
				&cli.StringFlag{
					Name:  "repository",
					Usage: "Fully qualified repository for unqualified tags in the layout",
				},
			},
			Action: crioImageImport,
		},
	},
}

func crioImageImport(c *cli.Context) error {
	if c.NArg() != 1 {
		return errors.New("image import requires one OCI layout directory or tar archive")
	}

	cfg, err := GetConfigFromContext(c)
	if err != nil {
		return err
	}

	backend, err := cfg.ResolveImageBackend()
	if err != nil {
		return err
	}

	if c.IsSet("backend") {
		backend = config.ImageBackend(c.String("backend"))
	}

	if backend != config.ImageBackendNative {
		return fmt.Errorf("image import requires the %q backend", config.ImageBackendNative)
	}

	store := cfg.NativeStore
	if c.IsSet("store") {
		store = config.NativeStoreConfig{Root: c.String("store")}
	}

	return nativeImport(c, &store)
}
