package server

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	encconfig "github.com/containers/ocicrypt/config"
	"github.com/cri-o/crio-credential-provider/pkg/auth"
	"github.com/docker/distribution/registry/api/errcode"
	"github.com/google/uuid"
	"github.com/opencontainers/go-digest"
	"go.podman.io/image/v5/docker/reference"
	imageTypes "go.podman.io/image/v5/types"
	types "k8s.io/cri-api/pkg/apis/runtime/v1"
	crierrors "k8s.io/cri-api/pkg/errors"

	libsandbox "github.com/cri-o/cri-o/internal/lib/sandbox"
	"github.com/cri-o/cri-o/internal/log"
	"github.com/cri-o/cri-o/internal/storage"
	"github.com/cri-o/cri-o/server/metrics"
	"github.com/cri-o/cri-o/utils"
)

// PullImage pulls a image with authentication config.
func (s *Server) PullImage(
	ctx context.Context,
	req *types.PullImageRequest,
) (*types.PullImageResponse, error) {
	ctx, span := log.StartSpan(ctx)
	defer span.End()
	// TODO: what else do we need here? (Signatures when the story isn't just pulling from docker://)
	var err error

	image := ""
	img := req.GetImage()

	if img != nil {
		image = img.GetImage()
	}

	log.Infof(ctx, "Pulling image: %s", image)

	pullArgs := pullArguments{image: image}

	// set the default imageServer. It will be replaced later if required
	defaultImageServer, err := s.StorageImageServer(nil)
	if err != nil {
		return nil, err
	}

	pullArgs.imageServer = defaultImageServer

	// name is the name of the pod sandbox the image gets pulled for.
	var name string

	sc := req.GetSandboxConfig()
	if sc != nil {
		if sc.GetMetadata() != nil {
			pullArgs.namespace = sc.GetMetadata().GetNamespace()
			name = libsandbox.PodName(sc.GetMetadata())
		}

		// Keep the pod in the deduplication key if the pull uses the
		// credentials of the pod from a namespaced auth file, which other pods
		// in the same namespace may not have, and keep the pod cgroup if the
		// pull runs in it. Leave both out otherwise, so that pulls of the same
		// image for different pods (for example replicas of a deployment) are
		// done only once.
		if s.namespacedAuthFileExists(ctx, image, pullArgs.namespace) {
			pullArgs.namespacedAuth = true
			pullArgs.pod = name
		}

		if s.config.SeparatePullCgroup == utils.PodCgroupName {
			pullArgs.sandboxCgroup = sc.GetLinux().GetCgroupParent()
		}

		var sbErr error

		podID, err := s.PodIDForName(name)
		if err != nil {
			log.Debugf(
				ctx,
				"PodIDForName(%s) failed during image pull, falling back to host image store: %v",
				name,
				err,
			)
		} else {
			var sb *libsandbox.Sandbox

			sb, sbErr = s.LookupSandbox(podID)
			if sbErr != nil {
				log.Debugf(
					ctx,
					"Failed to retrieve sandbox for image %s (podID: %s): %v",
					name,
					podID,
					sbErr,
				)
			} else {
				pullArgs.imageServer, sbErr = s.StorageImageServer(sb)
				if sbErr != nil {
					log.Debugf(ctx, "Failed to get image server for sandbox %s: %v", podID, sbErr)
				}
			}
		}

		// Double-check the runtime handler from the image spec.
		// Warn if we use the default ImageServer when we should have a runtimePulled one.
		runtimes, _ := s.config.RuntimeHandlers()

		r, ok := runtimes[img.GetRuntimeHandler()]
		if ok && r.RuntimePullImage && (err != nil || sbErr != nil) {
			log.Debugf(
				ctx,
				"Runtime handler for image %s is configured for runtime pull, but couldn't get the proper ImageServer",
				name,
			)

			if err != nil {
				return nil, err
			}

			return nil, sbErr
		}
	}

	pullArgs.credentials, err = credentialsFromAuth(req.GetAuth())
	if err != nil {
		log.Debugf(ctx, "Error decoding authentication for image %s: %v", image, err)

		return nil, err
	}

	// We use the server's pullOperationsInProgress to record which images are
	// currently being pulled. This allows for avoiding pulling the same image
	// in parallel. Hence, if a given image is currently being pulled, we wait
	// for the pulling goroutine to finish and re-use its results.
	// failedOp is the pull which this caller waited for and which failed
	// because its own caller went away.
	var pullOp, failedOp *pullOperation

	for {
		// Do not start or retry a pull nobody is waiting for anymore.
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("pull image %s: %w", image, err)
		}

		var inProgress bool

		pullOp, inProgress = s.startOrJoinPullOperation(&pullArgs, name, failedOp)
		if !inProgress {
			s.runPullOperation(ctx, &pullArgs, pullOp)

			break
		}

		log.Debugf(ctx, "Waiting for in-progress pull of image: %s", image)

		if err := s.waitForPullOperation(ctx, pullOp); err != nil {
			return nil, fmt.Errorf("wait for in-progress pull of image %s: %w", image, err)
		}

		// A pull with a namespaced auth file does not get retried: the
		// failed attempt consumed the file, and the path may hold the file of
		// another pod by now. The kubelet retries the pull and lets the
		// credential provider write a new file.
		if pullOp.err == nil || !pullOp.callerGone || pullOp.namespacedAuth {
			break
		}

		log.Infof(
			ctx,
			"Retrying pull of image %s because the caller of the in-progress pull went away: %v",
			image,
			pullOp.err,
		)

		failedOp = pullOp
	}

	if pullOp.err != nil {
		if errors.Is(pullOp.err, syscall.ECONNREFUSED) {
			return nil, fmt.Errorf("%w: %w", crierrors.ErrRegistryUnavailable, pullOp.err)
		}

		return nil, storage.WrapSignatureCRIErrorIfNeeded(pullOp.err)
	}

	log.Infof(ctx, "Pulled image: %s", pullOp.imageRef)

	return &types.PullImageResponse{
		ImageRef: pullOp.imageRef,
	}, nil
}

// startOrJoinPullOperation returns the in-progress pull operation for the
// provided arguments or registers a new one if none exists. Without a
// namespaced auth file, it also joins a pull of the pod which uses one, because
// the file of the pod may have been consumed by that pull already. A caller
// retrying failedOp joins its replacement, so that all its waiters share a
// single retry.
func (s *Server) startOrJoinPullOperation(
	pullArgs *pullArguments,
	pod string,
	failedOp *pullOperation,
) (pullOp *pullOperation, inProgress bool) {
	s.pullOperationsLock.Lock()
	defer s.pullOperationsLock.Unlock()

	// Prefer the pull of the pod with its auth file over a shared one, which
	// may lack the credentials.
	if !pullArgs.namespacedAuth && pod != "" {
		podArgs := *pullArgs
		podArgs.namespacedAuth = true
		podArgs.pod = pod

		if pullOp, inProgress = s.pullOperationsInProgress[podArgs]; inProgress {
			pullOp.waiters++

			return pullOp, true
		}
	}

	// Waiters of a failed pull share its replacement, even if it finished.
	if failedOp != nil && failedOp.replacement != nil {
		failedOp.replacement.waiters++

		return failedOp.replacement, true
	}

	pullOp, inProgress = s.pullOperationsInProgress[*pullArgs]
	if !inProgress {
		pullOp = &pullOperation{done: make(chan struct{}), namespacedAuth: pullArgs.namespacedAuth}
		s.pullOperationsInProgress[*pullArgs] = pullOp
	}

	if failedOp != nil {
		failedOp.replacement = pullOp
	}

	if inProgress {
		pullOp.waiters++

		return pullOp, true
	}

	s.imagePullsInProgress[pullArgs.image]++
	storage.ImageBeingPulled.Store(pullArgs.image, true)

	return pullOp, false
}

// runPullOperation runs the pull for a pull operation registered by
// startOrJoinPullOperation and releases its waiters afterwards.
func (s *Server) runPullOperation(
	ctx context.Context,
	pullArgs *pullArguments,
	pullOp *pullOperation,
) {
	pullOp.err = errors.New("pullImage was aborted by a Go panic")

	defer s.finishPullOperation(ctx, pullArgs, pullOp)

	pullOp.imageRef, pullOp.err = s.pullImage(ctx, pullArgs)
	pullOp.callerGone = pullOp.err != nil && ctx.Err() != nil
}

// finishPullOperation unregisters a pull operation and releases its waiters.
func (s *Server) finishPullOperation(
	ctx context.Context,
	pullArgs *pullArguments,
	pullOp *pullOperation,
) {
	s.pullOperationsLock.Lock()
	defer s.pullOperationsLock.Unlock()

	delete(s.pullOperationsInProgress, *pullArgs)

	s.imagePullsInProgress[pullArgs.image]--
	if s.imagePullsInProgress[pullArgs.image] == 0 {
		delete(s.imagePullsInProgress, pullArgs.image)
		storage.ImageBeingPulled.Delete(pullArgs.image)
	}

	if pullOp.waiters > 0 {
		log.Debugf(
			ctx,
			"Sharing pull result of image %s with %d waiting callers",
			pullArgs.image,
			pullOp.waiters,
		)
	}

	close(pullOp.done)
}

// waitForPullOperation waits for an in-progress pull operation to finish. It
// returns early with the context error if the context of the waiting caller
// is done, while the pull itself continues.
func (s *Server) waitForPullOperation(ctx context.Context, pullOp *pullOperation) error {
	select {
	case <-pullOp.done:
		return nil
	case <-ctx.Done():
		s.pullOperationsLock.Lock()
		pullOp.waiters--
		s.pullOperationsLock.Unlock()

		return ctx.Err()
	}
}

// pullImage performs the actual pull operation of PullImage. Used to separate
// the pull implementation from the pullCache logic in PullImage and improve
// readability and maintainability.
// It returns the image ID string suitable for PullImageResponse.ImageRef.
func (s *Server) pullImage(ctx context.Context, pullArgs *pullArguments) (string, error) {
	var err error

	ctx, span := log.StartSpan(ctx)
	defer span.End()

	sourceCtx, err := s.contextForNamespace(pullArgs.namespace)
	if err != nil {
		return "", fmt.Errorf("get context for namespace: %w", err)
	}

	log.Debugf(
		ctx,
		"Using pull policy path for image %s: %q",
		pullArgs.image,
		sourceCtx.SignaturePolicyPath,
	)

	// Only use a namespaced auth file if it already existed when choosing the
	// deduplication key, so that a pull shared between pods never uses the
	// credentials of a single pod. A file written in the meantime is left
	// for the pull of the pod it belongs to.
	if pullArgs.namespacedAuth {
		authCleanup, err := s.prepareTempAuthFile(
			ctx,
			&sourceCtx,
			pullArgs.image,
			pullArgs.namespace,
		)
		if err != nil {
			return "", fmt.Errorf("prepare temp auth file: %w", err)
		}
		defer authCleanup()
	}

	sourceCtx.DockerLogMirrorChoice = true // Add info level log of the pull source
	if pullArgs.credentials.Username != "" {
		sourceCtx.DockerAuthConfig = &pullArgs.credentials
	}

	decryptConfig, err := getDecryptionKeys(s.config.DecryptionKeysPath)
	if err != nil {
		return "", err
	}

	cgroup := ""

	if s.config.SeparatePullCgroup != "" {
		if !s.config.CgroupManager().IsSystemd() {
			return "", errors.New("--separate-pull-cgroup is supported only with systemd")
		}

		if s.config.SeparatePullCgroup == utils.PodCgroupName {
			cgroup = pullArgs.sandboxCgroup
		} else {
			cgroup = s.config.SeparatePullCgroup
			if !strings.Contains(cgroup, ".slice") {
				return "", fmt.Errorf("invalid systemd cgroup %q", cgroup)
			}
		}
	}

	remoteCandidates, err := pullArgs.imageServer.CandidatesForPotentiallyShortImageName(
		s.config.SystemContext,
		pullArgs.image,
	)
	if err != nil {
		return "", err
	}
	// CandidatesForPotentiallyShortImageName is defined never to return an empty slice on success, so if the loop considers all candidates
	// and they all fail, this error value should be overwritten by a real failure.
	lastErr := errors.New("internal error: pullImage failed but reported no error reason")

	for _, remoteCandidateName := range remoteCandidates {
		imageRef, err := s.pullImageCandidate(
			ctx,
			&sourceCtx,
			remoteCandidateName,
			decryptConfig,
			cgroup,
			pullArgs.imageServer,
		)
		if err == nil {
			// Update metric for successful image pulls
			metrics.Instance().MetricImagePullsSuccessesInc(remoteCandidateName)

			return s.resolveImageRefToID(ctx, imageRef, pullArgs.imageServer)
		}

		lastErr = err
	}

	return "", lastErr
}

// contextForNamespace takes the provided namespace and returns a modifiable
// copy of the servers system context.
func (s *Server) contextForNamespace(namespace string) (imageTypes.SystemContext, error) {
	sysCtx := *s.config.SystemContext // A shallow copy we can modify

	if namespace != "" {
		policyPath := filepath.Join(s.config.SignaturePolicyDir, namespace+".json")
		if _, err := os.Stat(policyPath); err == nil {
			sysCtx.SignaturePolicyPath = policyPath
		} else if !os.IsNotExist(err) {
			return sysCtx, fmt.Errorf("read policy path %s: %w", policyPath, err)
		}
	}

	return sysCtx, nil
}

// namespacedAuthFileExists returns true if the credential provider wrote an
// auth file for the image in the namespace. It also returns true if this
// cannot be determined, so that the pull does not get shared. If the path of
// the file cannot be built, preparing the auth file reports that error. If
// only the stat fails, the pull runs with the default credentials, like
// without this check.
func (s *Server) namespacedAuthFileExists(ctx context.Context, imageRef, namespace string) bool {
	if namespace == "" {
		return false
	}

	authFilePath, err := s.namespacedAuthFilePath(imageRef, namespace)
	if err != nil {
		log.Debugf(ctx, "Unable to get namespaced auth file path: %v", err)

		return true
	}

	log.Debugf(ctx, "Looking for namespaced auth JSON file in: %s", authFilePath)

	_, err = os.Stat(authFilePath)

	return !errors.Is(err, os.ErrNotExist)
}

// namespacedAuthFilePath returns the path of the auth file the credential
// provider writes for the image in the namespace.
func (s *Server) namespacedAuthFilePath(imageRef, namespace string) (string, error) {
	// Normalize the image ref to use the same format as the credential provider, see:
	// https://github.com/kubernetes/kubernetes/blob/6070f5a/pkg/kubelet/images/image_manager.go#L192-L195
	// which calls into:
	// https://github.com/kubernetes/kubernetes/blob/6070f5a/pkg/util/parsers/parsers.go#L29-L37
	//
	// This can cause (for our use case acceptable) races, if multiple images
	// with the same prefix are pulled on the same node, for example:
	// registry.local/image:latest and registry.local/image:tag will both
	// resolve to the image.Name(): registry.local/image
	// This could lead into the credential provider writing just a single temp
	// auth file instead of two, while CRI-O would be just able to take one
	// during the pull, causing the other image pull to fail. If that happens,
	// then the backoff of the kubelet should re-initiate the pull cycle by
	// calling the credential provider again and writing a new auth file.
	image, err := reference.ParseNormalizedNamed(imageRef)
	if err != nil {
		return "", fmt.Errorf("parse image name: %w", err)
	}

	// Follow the strict format of <NAMESPACE>-<IMAGE_NAME_SHA256>.json to resolve possible auth files.
	authFilePath, err := auth.FilePath(s.config.NamespacedAuthDir, namespace, image.Name())
	if err != nil {
		return "", fmt.Errorf("get auth file path: %w", err)
	}

	return authFilePath, nil
}

// prepareTempAuthFile checks is a namespaced auth file is available for the
// provided imageRef and namespace. If that's the case, then it moves it to a
// temporary location for singular usage, modifies the provided system context
// and returns a cleanup function to remove the file if the pull has been done.
func (s *Server) prepareTempAuthFile(
	ctx context.Context,
	sysCtx *imageTypes.SystemContext,
	imageRef, namespace string,
) (cleanup func(), err error) {
	cleanup = func() {}

	authFilePath, err := s.namespacedAuthFilePath(imageRef, namespace)
	if err != nil {
		return cleanup, err
	}

	if _, err := os.Stat(authFilePath); err != nil {
		return cleanup, nil
	}

	log.Infof(ctx, "Using auth file for namespace %s: %s", namespace, authFilePath)

	removeAuthFilePath := func() {
		if err := os.RemoveAll(authFilePath); err != nil {
			log.Errorf(
				ctx,
				"Unable to remove auth file path due to error in temp auth file prep: %v",
				err,
			)
		}
	}

	inUseAuthDirPath := filepath.Join(s.config.NamespacedAuthDir, "in-use")
	if err := os.MkdirAll(inUseAuthDirPath, 0o700); err != nil {
		removeAuthFilePath()

		return cleanup, fmt.Errorf("unable to ensure in-use auth dir: %w", err)
	}

	ext := filepath.Ext(authFilePath)
	newAuthFileName := fmt.Sprintf(
		"%s-%s%s",
		strings.TrimSuffix(filepath.Base(authFilePath), ext),
		uuid.New(),
		ext,
	)

	tempAuthFilePath := filepath.Join(inUseAuthDirPath, newAuthFileName)
	if err := os.Rename(authFilePath, tempAuthFilePath); err != nil {
		removeAuthFilePath()

		return cleanup, fmt.Errorf("unable to move auth file path to temporary location: %w", err)
	}

	sysCtx.AuthFilePath = tempAuthFilePath
	cleanup = func() {
		if err := os.RemoveAll(tempAuthFilePath); err != nil {
			log.Warnf(ctx, "Unable to remove auth file: %s", tempAuthFilePath)
		} else {
			log.Debugf(ctx, "Removed temp auth file: %s", tempAuthFilePath)
		}
	}

	return cleanup, nil
}

func (s *Server) pullImageCandidate(
	ctx context.Context,
	sourceCtx *imageTypes.SystemContext,
	remoteCandidateName storage.RegistryImageReference,
	decryptConfig *encconfig.DecryptConfig,
	cgroup string,
	is storage.ImageServer,
) (storage.RegistryImageReference, error) {
	// Collect pull progress metrics
	progress := make(chan imageTypes.ProgressProperties)
	defer close(progress)

	if deadline, ok := ctx.Deadline(); ok {
		log.Debugf(ctx, "Pull timeout is: %s", time.Until(deadline))
	}

	// Cancel the pull if no progress is made
	pullCtx, cancel := context.WithCancel(ctx)
	go consumeImagePullProgress(
		ctx,
		cancel,
		s.ContainerServer.Config().PullProgressTimeout,
		progress,
		remoteCandidateName,
	)

	repoDigest, err := is.PullImage(pullCtx, remoteCandidateName, &storage.ImageCopyOptions{
		SourceCtx:        sourceCtx,
		DestinationCtx:   s.config.SystemContext,
		OciDecryptConfig: decryptConfig,
		ProgressInterval: s.ContainerServer.Config().PullProgressTimeout / 10,
		Progress:         progress,
		CgroupPull: storage.CgroupPullConfiguration{
			UseNewCgroup: s.config.SeparatePullCgroup != "",
			ParentCgroup: cgroup,
		},
		AdditionalArtifactStores: s.config.AdditionalArtifactStores,
	})
	if err != nil {
		log.Debugf(ctx, "Error pulling image %s: %v", remoteCandidateName, err)
		tryIncrementImagePullFailureMetric(remoteCandidateName, err)

		return storage.RegistryImageReference{}, err
	}

	return repoDigest, nil
}

// resolveImageRefToID converts a pulled image reference (repo@digest) to a
// storage image ID suitable for PullImageResponse.ImageRef. For regular
// container images the ID is looked up via ImageStatusByName. For OCI artifacts
// (which are not stored in container storage) it falls back to the artifact
// store.
func (s *Server) resolveImageRefToID(
	ctx context.Context,
	imageRef storage.RegistryImageReference,
	is storage.ImageServer,
) (string, error) {
	// Try resolving as a regular container image first.
	imageResult, err := is.ImageStatusByName(s.config.SystemContext, imageRef)
	if err == nil {
		return imageResult.ID.IDStringForOutOfProcessConsumptionOnly(), nil
	}

	// Fall back to the artifact store for OCI artifacts.
	artifact, artifactErr := s.ArtifactStore().
		Status(ctx, imageRef.StringForOutOfProcessConsumptionOnly())
	if artifactErr != nil {
		return "", fmt.Errorf(
			"resolve pulled image %s: not found in container storage (%w) or artifact store (%w)",
			imageRef,
			err,
			artifactErr,
		)
	}

	return artifact.CRIImage().GetId(), nil
}

// consumeImagePullProgress consumes progress and turns it into metrics updates.
// It also checks if progress is being made within a constant timeout.
// If the timeout is reached because no progress updates have been made, then
// the cancel function will be called.
func consumeImagePullProgress(
	ctx context.Context,
	cancel context.CancelFunc,
	pullProgressTimeout time.Duration,
	progress <-chan imageTypes.ProgressProperties,
	remoteCandidateName storage.RegistryImageReference,
) {
	timer := time.AfterFunc(pullProgressTimeout, func() {
		if pullProgressTimeout != 0 {
			log.Warnf(
				ctx,
				"Timed out on waiting up to %s for image pull progress updates",
				pullProgressTimeout,
			)
			cancel()
		}
	})

	timer.Stop()       // don't start the timer immediately
	defer timer.Stop() // ensure that the timer is stopped when we exit the progress loop

	for p := range progress {
		timer.Reset(pullProgressTimeout)

		if p.Event == imageTypes.ProgressEventSkipped {
			// Skipped digests metrics
			tryRecordSkippedMetric(ctx, remoteCandidateName, p.Artifact.Digest)
		}

		if p.Artifact.Size > 0 {
			log.Debugf(ctx, "ImagePull (%v): %s (%s): %v bytes (%.2f%%)",
				p.Event, remoteCandidateName, p.Artifact.Digest, p.Offset,
				float64(p.Offset)/float64(p.Artifact.Size)*100,
			)
		} else {
			log.Debugf(ctx, "ImagePull (%v): %s (%s): %v bytes",
				p.Event, remoteCandidateName, p.Artifact.Digest, p.Offset,
			)
		}

		// Metrics for image pulls bytes
		metrics.Instance().MetricImagePullsBytesAdd(
			float64(p.OffsetUpdate),
			p.Artifact.MediaType,
			p.Artifact.Size,
		)

		// Metrics for size histogram
		if p.Event == imageTypes.ProgressEventDone {
			metrics.Instance().MetricImagePullsLayerSizeObserve(p.Artifact.Size)
		}
	}
}

func tryIncrementImagePullFailureMetric(img storage.RegistryImageReference, err error) {
	// We try to cover some basic use-cases
	const labelUnknown = "UNKNOWN"

	label := labelUnknown

	// Docker registry errors
	for _, desc := range errcode.GetErrorAllDescriptors() {
		if strings.Contains(err.Error(), desc.Message) {
			label = desc.Value

			break
		}
	}

	if label == labelUnknown {
		if strings.Contains(err.Error(), "connection refused") { //nolint:gocritic
			label = "CONNECTION_REFUSED"
		} else if strings.Contains(err.Error(), "connection timed out") {
			label = "CONNECTION_TIMEOUT"
		} else if strings.Contains(err.Error(), "404 (Not Found)") {
			label = "NOT_FOUND"
		}
	}

	// Update metric for failed image pulls
	metrics.Instance().MetricImagePullsFailuresInc(img, label)
}

func tryRecordSkippedMetric(
	ctx context.Context,
	name storage.RegistryImageReference,
	someBlobDigest digest.Digest,
) {
	// NOTE: This "layer" identification looks like a digested image reference, but
	// it isn’t one:
	// - the digest references a layer or config, not a manifest
	// - "name" may contain a digest already, so this results in name@manifestDigest@someOtherdigest
	layer := fmt.Sprintf(
		"%s@%s",
		name.StringForOutOfProcessConsumptionOnly(),
		someBlobDigest.String(),
	)
	log.Debugf(ctx, "Skipped layer %s", layer)
	metrics.Instance().MetricImageLayerReuseInc(layer)
}

// credentialsFromAuth returns the registry credentials of the CRI auth config.
// They are empty if the auth config specifies no username.
func credentialsFromAuth(authConfig *types.AuthConfig) (imageTypes.DockerAuthConfig, error) {
	username := authConfig.GetUsername()
	password := authConfig.GetPassword()

	if authConfig.GetAuth() != "" {
		var err error

		username, password, err = decodeDockerAuth(authConfig.GetAuth())
		if err != nil {
			return imageTypes.DockerAuthConfig{}, err
		}
	}

	// Specifying a username indicates the user intends to send authentication to the registry.
	if username == "" {
		return imageTypes.DockerAuthConfig{}, nil
	}

	return imageTypes.DockerAuthConfig{
		Username: username,
		Password: password,
	}, nil
}

func decodeDockerAuth(s string) (user, password string, _ error) {
	decoded, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return "", "", err
	}

	parts := strings.SplitN(string(decoded), ":", 2)
	if len(parts) != 2 {
		// if it's invalid just skip, as docker does
		return "", "", nil
	}

	user = parts[0]
	password = strings.Trim(parts[1], "\x00")

	return user, password, nil
}
