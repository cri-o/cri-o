//go:build !linux

package criocli

import (
	"errors"

	"github.com/urfave/cli/v2"

	"github.com/cri-o/cri-o/pkg/config"
)

var errNativeUnsupported = errors.New("native storage is supported on Linux only")

func nativeImport(*cli.Context, *config.NativeStoreConfig) error { return errNativeUnsupported }
func nativeCheck(*cli.Context, *config.NativeStoreConfig) error  { return errNativeUnsupported }
func nativeWipe(*cli.Context, *config.NativeStoreConfig) error   { return errNativeUnsupported }
func nativePreflight(*cli.Context, *config.Config) error         { return errNativeUnsupported }
