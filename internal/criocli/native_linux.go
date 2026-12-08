package criocli

import (
	"errors"
	"fmt"

	"github.com/urfave/cli/v2"

	"github.com/cri-o/cri-o/internal/storage/native"
	"github.com/cri-o/cri-o/pkg/config"
)

func nativeImport(c *cli.Context, cfg *config.NativeStoreConfig) (retErr error) {
	store, err := native.Open(cfg.Root, cfg.ImageStore, true)
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, store.Close()) }()

	names, err := store.Import(c.Context, c.Args().First(), c.String("repository"))
	if err != nil {
		return err
	}

	for _, name := range names {
		if _, err := fmt.Fprintln(c.App.Writer, name); err != nil {
			return err
		}
	}

	return nil
}

func nativeCheck(c *cli.Context, cfg *config.NativeStoreConfig) (retErr error) {
	if !c.Bool("quick") || c.Bool("repair") || c.Bool("force") || c.Bool("wipe") || c.IsSet("age") {
		return errors.New("native storage currently supports only crio check --quick")
	}

	store, err := native.Open(cfg.Root, cfg.ImageStore, false)
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, store.Close()) }()

	return store.Check(c.Context)
}

func nativeWipe(c *cli.Context, cfg *config.NativeStoreConfig) (retErr error) {
	if !c.Bool("force") {
		// Native startup reconciles the runtime and pending network
		// cleanup. Wiping blindly here would discard those records.
		return nil
	}

	store, err := native.OpenForWipe(cfg.Root, cfg.ImageStore)
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, store.Close()) }()

	return store.Wipe(cfg.RunRoot)
}
