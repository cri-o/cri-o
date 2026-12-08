package storage

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"go.podman.io/image/v5/types"
	"oras.land/oras-go/v2/registry/remote/auth"

	"github.com/cri-o/cri-o/internal/storage/native"
)

func (s *nativeImages) pullFromRegistry(
	ctx context.Context,
	name RegistryImageReference,
	options *ImageCopyOptions,
	policy *native.Policy,
	sandboxID string,
	sources []native.RegistrySource,
) (string, error) {
	return tryNativeRegistrySources(ctx, sources,
		func(source *native.RegistrySource) (string, error) {
			return withNativeRegistryEndpoint(
				ctx,
				&s.registryClients,
				name,
				source,
				options.SourceCtx,
				policy,
				func(logical, physical string, pullOptions *native.PullOptions, insecure bool) (string, error) {
					pullOptions.Decryption = options.OciDecryptConfig
					pullOptions.MetadataOnly = sandboxID != ""
					pullOptions.SandboxID = sandboxID
					pullOptions.Progress = nativeProgressReporter(ctx, options.Progress)
					pullOptions.ProgressInterval = options.ProgressInterval
					pullOptions.ParallelLayers = s.maxParallelLayers

					if options.CgroupPull.UseNewCgroup && sandboxID == "" {
						pullOptions.Transfer = func(ctx context.Context, stage string, work *native.PullWork) error {
							request := nativePullRequest{
								Logical:          logical,
								Physical:         physical,
								Stage:            stage,
								ParentCgroup:     options.CgroupPull.ParentCgroup,
								ProgressInterval: pullOptions.ProgressInterval,
								ParallelLayers:   pullOptions.ParallelLayers,
								Decryption:       pullOptions.Decryption,
								Credentials:      pullOptions.Credentials,
								PlainHTTP:        pullOptions.PlainHTTP,
								Insecure:         insecure,
								Work:             work,
							}
							if sys := options.SourceCtx; sys != nil {
								request.DockerCertPath = sys.DockerCertPath
								request.DockerCertDir = sys.DockerPerHostCertDirPath
							}

							return runNativePullTransfer(ctx, &request, options.Progress)
						}
					}

					pulled, err := s.store.PullFrom(ctx, logical, physical, pullOptions)
					if !errors.Is(err, native.ErrArtifactManifest) || pullOptions.MetadataOnly {
						return pulled, err
					}

					asset, _, err := s.store.PullArtifactFrom(
						ctx,
						logical,
						physical,
						pullOptions,
						native.ArtifactOptions{Owner: native.ArtifactGeneral},
					)
					if err != nil {
						return "", err
					}

					return name.Raw().Name() + "@" + asset.Descriptor.Digest.String(), nil
				},
			)
		})
}

func (s *nativeImages) registryPaths(sys *types.SystemContext) (path, dropIns string) {
	path, dropIns = s.registryPath, s.registryDropIns

	if sys != nil {
		if sys.SystemRegistriesConfPath != "" {
			path = sys.SystemRegistriesConfPath
		}

		if sys.SystemRegistriesConfDirPath != "" {
			dropIns = sys.SystemRegistriesConfDirPath
		}
	}

	return path, dropIns
}

func (s *nativeImages) registryConfig(
	ctx context.Context,
	sys *types.SystemContext,
) (*native.RegistryConfig, error) {
	path, dropIns := s.registryPaths(sys)

	config, err := s.registries.Load(ctx, path, dropIns)
	if config == nil {
		return nil, err
	}

	return config, nil
}

func (s *nativeImages) registrySources(
	ctx context.Context,
	name RegistryImageReference,
	sys *types.SystemContext,
) ([]native.RegistrySource, error) {
	config, err := s.registryConfig(ctx, sys)
	if err != nil {
		return nil, err
	}

	return config.Sources(name.StringForOutOfProcessConsumptionOnly())
}

// ReloadNativeRegistryConfig refreshes native rules for SIGHUP and file events.
func ReloadNativeRegistryConfig(
	ctx context.Context,
	service ImageServer,
	sys *types.SystemContext,
) error {
	if images, ok := service.(*nativeImages); ok {
		path, dropIns := images.registryPaths(sys)

		_, err := images.registries.Load(ctx, path, dropIns)

		return err
	}

	return nil
}

// NativeRegistryReloadError reports a failed reload while the last rules remain active.
func NativeRegistryReloadError(service ImageServer, sys *types.SystemContext) string {
	if images, ok := service.(*nativeImages); ok {
		path, dropIns := images.registryPaths(sys)

		return images.registries.ReloadError(path, dropIns)
	}

	return ""
}

func tryNativeRegistrySources[T any](
	ctx context.Context,
	sources []native.RegistrySource,
	pull func(*native.RegistrySource) (T, error),
) (T, error) {
	var zero T

	var failures []error

	for _, source := range sources {
		pulled, err := pull(&source)
		if err == nil {
			return pulled, nil
		}

		if ctx.Err() != nil {
			return zero, ctx.Err()
		}

		failures = append(failures, fmt.Errorf("%s: %w", source.Reference, err))
	}

	return zero, errors.Join(failures...)
}

func withNativeRegistryEndpoint[T any](
	ctx context.Context,
	clients *nativeRegistryClientPool,
	name RegistryImageReference,
	source *native.RegistrySource,
	sys *types.SystemContext,
	policy *native.Policy,
	pull func(string, string, *native.PullOptions, bool) (T, error),
) (T, error) {
	var zero T

	endpoint, err := nativeRegistryReference(source.Reference)
	if err != nil {
		return zero, err
	}

	credentials, err := nativeRegistryCredentials(ctx, name, endpoint, sys)
	if err != nil {
		return zero, err
	}

	insecure := source.Insecure

	if sys != nil && name.Registry() == endpoint.Registry() {
		switch sys.DockerInsecureSkipTLSVerify {
		case types.OptionalBoolTrue:
			insecure = true
		case types.OptionalBoolFalse:
			insecure = false
		}
	}

	client, err := clients.client(name, endpoint, sys, insecure)
	if err != nil {
		return zero, err
	}

	logical := name.StringForOutOfProcessConsumptionOnly()
	options := native.PullOptions{
		Client:      client.client,
		TokenClient: client.tokenClient,
		Credentials: credentials,
		Policy:      policy,
	}

	pulled, err := pull(logical, source.Reference, &options, insecure)
	if err == nil || !insecure || !errors.Is(err, http.ErrSchemeMismatch) {
		return pulled, err
	}

	options.PlainHTTP = true

	return pull(logical, source.Reference, &options, insecure)
}

func nativeProgressReporter(
	ctx context.Context,
	output chan<- types.ProgressProperties,
) func(native.PullProgress) {
	if output == nil {
		return nil
	}

	return func(p native.PullProgress) {
		event := types.ProgressEventRead

		switch {
		case p.Done:
			event = types.ProgressEventDone
		case p.Offset == 0:
			event = types.ProgressEventNewArtifact
		}

		properties := types.ProgressProperties{
			Event:        event,
			Offset:       p.Offset,
			OffsetUpdate: p.Bytes,
			Artifact: types.BlobInfo{
				Digest:    p.Descriptor.Digest,
				Size:      p.Descriptor.Size,
				MediaType: p.Descriptor.MediaType,
			},
		}

		select {
		case output <- properties:
		case <-ctx.Done():
		}
	}
}

func nativeRegistryCredentials(
	ctx context.Context,
	logical, endpoint RegistryImageReference,
	sys *types.SystemContext,
) (auth.Credential, error) {
	if sys != nil && logical.Registry() == endpoint.Registry() {
		if sys.DockerBearerRegistryToken != "" {
			return auth.Credential{AccessToken: sys.DockerBearerRegistryToken}, nil
		}

		if credentials := sys.DockerAuthConfig; credentials != nil {
			return auth.Credential{
				Username:     credentials.Username,
				Password:     credentials.Password,
				RefreshToken: credentials.IdentityToken,
			}, nil
		}
	}

	credentials, err := nativeAuthCredentials(ctx, sys, endpoint)
	if err != nil {
		return auth.EmptyCredential, fmt.Errorf(
			"get registry credentials for %s: %w",
			endpoint,
			err,
		)
	}

	return credentials, nil
}
