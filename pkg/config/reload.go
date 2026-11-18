package config

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/sirupsen/logrus"
	"go.podman.io/image/v5/pkg/sysregistriesv2"
	"tags.cncf.io/container-device-interface/pkg/cdi"

	"github.com/cri-o/cri-o/internal/config/seccomp"
	"github.com/cri-o/cri-o/internal/log"
)

// Reload reloads the configuration for the single crio.conf and the drop-in
// configuration directory.
func (c *Config) Reload(ctx context.Context) error {
	log.Infof(ctx, "Reloading configuration")

	// Reload the config
	newConfig, err := DefaultConfig()
	if err != nil {
		return fmt.Errorf("unable to create default config: %w", err)
	}

	if _, err := os.Stat(c.singleConfigPath); !os.IsNotExist(err) {
		if err := newConfig.UpdateFromFile(ctx, c.singleConfigPath); err != nil {
			return fmt.Errorf("update config from single file: %w", err)
		}
	} else {
		log.Infof(ctx, "Skipping not-existing config file %q", c.singleConfigPath)
	}

	if _, err := os.Stat(c.dropInConfigDir); !os.IsNotExist(err) {
		if err := newConfig.UpdateFromPath(ctx, c.dropInConfigDir); err != nil {
			return fmt.Errorf("update config from path: %w", err)
		}
	} else {
		log.Infof(ctx, "Skipping not-existing config path %q", c.dropInConfigDir)
	}

	// Reload all available options
	if err := c.ReloadLogLevel(newConfig); err != nil {
		return err
	}

	if err := c.ReloadLogFilter(newConfig); err != nil {
		return err
	}

	if err := c.ReloadPauseImage(newConfig); err != nil {
		return err
	}

	c.ReloadPinnedImages(newConfig)

	if err := c.ReloadRegistries(); err != nil {
		return err
	}

	c.ReloadDecryptionKeyConfig(newConfig)

	if err := c.ReloadSeccompProfile(newConfig); err != nil {
		return err
	}

	if err := c.ReloadAppArmorProfile(newConfig); err != nil {
		return err
	}

	if err := c.ReloadBlockIOConfig(newConfig); err != nil {
		return err
	}

	if err := c.ReloadRdtConfig(newConfig); err != nil {
		return err
	}

	if err := c.ReloadRuntimes(newConfig); err != nil {
		return err
	}

	if err := cdi.Configure(cdi.WithSpecDirs(newConfig.CDISpecDirs...)); err != nil {
		return err
	}

	return nil
}

// logConfig logs a config set operation as with info verbosity. Please always
// use this function for setting configuration options to ensure consistent
// log outputs.
func logConfig(option, value string) {
	logrus.Infof("Set config %s to %q", option, value)
}

// ReloadLogLevel updates the LogLevel with the provided `newConfig`. It errors
// if the level is not parsable.
func (c *Config) ReloadLogLevel(newConfig *Config) error {
	if c.LogLevel != newConfig.LogLevel {
		level, err := logrus.ParseLevel(newConfig.LogLevel)
		if err != nil {
			return err
		}
		// Always log this message without considering the current
		logrus.SetLevel(logrus.InfoLevel)
		logConfig("log_level", newConfig.LogLevel)

		logrus.SetLevel(level)

		c.LogLevel = newConfig.LogLevel
	}

	return nil
}

// ReloadLogFilter updates the LogFilter with the provided `newConfig`. It errors
// if the filter is not applicable.
func (c *Config) ReloadLogFilter(newConfig *Config) error {
	if c.LogFilter != newConfig.LogFilter {
		hook, err := log.NewFilterHook(newConfig.LogFilter)
		if err != nil {
			return err
		}

		logger := logrus.StandardLogger()
		log.RemoveHook(logger, "FilterHook")
		logConfig("log_filter", newConfig.LogFilter)
		logger.AddHook(hook)

		c.LogFilter = newConfig.LogFilter
	}

	return nil
}

func (c *Config) ReloadPauseImage(newConfig *Config) error {
	if c.PauseImage != newConfig.PauseImage {
		if _, err := newConfig.ParsePauseImage(); err != nil {
			return err
		}

		c.PauseImage = newConfig.PauseImage
		logConfig("pause_image", c.PauseImage)
	}

	if c.PauseImageAuthFile != newConfig.PauseImageAuthFile {
		if newConfig.PauseImageAuthFile != "" {
			if _, err := os.Stat(newConfig.PauseImageAuthFile); err != nil {
				return err
			}
		}

		c.PauseImageAuthFile = newConfig.PauseImageAuthFile
		logConfig("pause_image_auth_file", c.PauseImageAuthFile)
	}

	if c.PauseCommand != newConfig.PauseCommand {
		c.PauseCommand = newConfig.PauseCommand
		logConfig("pause_command", c.PauseCommand)
	}

	return nil
}

// ReloadPinnedImages replace the PinnedImages
// with the provided `newConfig.PinnedImages`.
// The method skips empty items and prints a log message.
func (c *Config) ReloadPinnedImages(newConfig *Config) {
	if len(newConfig.PinnedImages) == 0 {
		c.PinnedImages = []string{}

		logConfig("pinned_images", "[]")

		return
	}

	if cmp.Equal(c.PinnedImages, newConfig.PinnedImages,
		cmpopts.SortSlices(func(a, b string) bool {
			return a < b
		}),
	) {
		return
	}

	pinnedImages := []string{}

	for _, img := range newConfig.PinnedImages {
		if img != "" {
			pinnedImages = append(pinnedImages, img)
		}
	}

	logConfig("pinned_images", strings.Join(pinnedImages, ","))

	c.PinnedImages = pinnedImages
}

// ReloadRegistries reloads the registry configuration from the Configs
// `SystemContext`. The method errors in case of any update failure.
func (c *Config) ReloadRegistries() error {
	registries, err := sysregistriesv2.TryUpdatingCache(c.SystemContext)
	if err != nil {
		return fmt.Errorf(
			"system registries reload failed: %s: %w",
			sysregistriesv2.ConfigurationSourceDescription(c.SystemContext),
			err,
		)
	}

	logrus.Infof("Applied new registry configuration: %+v", registries)

	return nil
}

// ReloadDecryptionKeyConfig updates the DecryptionKeysPath with the provided
// `newConfig`.
func (c *Config) ReloadDecryptionKeyConfig(newConfig *Config) {
	if c.DecryptionKeysPath != newConfig.DecryptionKeysPath {
		logConfig("decryption_keys_path", newConfig.DecryptionKeysPath)
		c.DecryptionKeysPath = newConfig.DecryptionKeysPath
	}
}

// ReloadSeccompProfile reloads the seccomp profile and the baseline from the
// new config, which replace the old ones at once and only if both load. The
// profiles of the runtime handlers are reloaded by ReloadRuntimes, which
// knows which handlers the new config has.
func (c *Config) ReloadSeccompProfile(newConfig *Config) error {
	// Reload the seccomp profile in any case because its content could have
	// changed as well
	next := seccomp.New()

	if newConfig.SeccompProfile == "" {
		if err := next.LoadDefaultProfile(); err != nil {
			return fmt.Errorf("unable to load default seccomp profile: %w", err)
		}
	} else if err := next.LoadProfile(newConfig.SeccompProfile); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("unable to load seccomp profile: %w", err)
		}

		logrus.Info("Seccomp profile does not exist on disk, fallback to internal default profile")

		if err := next.LoadDefaultProfile(); err != nil {
			return fmt.Errorf("unable to load default seccomp profile: %w", err)
		}
	}

	// Reload the baseline in any case, because an empty value refers to the
	// seccomp profile, and the file content could have changed as well.
	if err := next.LoadBaselineProfile(newConfig.SeccompBaselineProfile, false); err != nil {
		return fmt.Errorf("unable to load seccomp baseline profile: %w", err)
	}

	c.seccompConfig.Replace(next)

	c.SeccompProfile = newConfig.SeccompProfile
	logConfig("seccomp_profile", c.SeccompProfile)

	c.SeccompBaselineProfile = newConfig.SeccompBaselineProfile
	logConfig("seccomp_baseline_profile", c.SeccompBaselineProfile)

	c.PrivilegedSeccompProfile = newConfig.PrivilegedSeccompProfile
	logConfig("privileged_seccomp_profile", c.PrivilegedSeccompProfile)

	return nil
}

// ReloadAppArmorProfile reloads the AppArmor profile from the new config if
// they differ.
func (c *Config) ReloadAppArmorProfile(newConfig *Config) error {
	if c.ApparmorProfile != newConfig.ApparmorProfile {
		if err := c.AppArmor().LoadProfile(newConfig.ApparmorProfile); err != nil {
			return fmt.Errorf("unable to reload apparmor_profile: %w", err)
		}

		c.ApparmorProfile = newConfig.ApparmorProfile
		logConfig("apparmor_profile", c.ApparmorProfile)
	}

	return nil
}

// ReloadBlockIOConfig reloads the blockio configuration from the new config.
func (c *Config) ReloadBlockIOConfig(newConfig *Config) error {
	if c.BlockIOConfigFile != newConfig.BlockIOConfigFile {
		if err := c.BlockIO().Load(newConfig.BlockIOConfigFile); err != nil {
			return fmt.Errorf("unable to reload blockio_config_file: %w", err)
		}

		c.BlockIOConfigFile = newConfig.BlockIOConfigFile
		logConfig("blockio_config_file", c.BlockIOConfigFile)
	}

	if c.BlockIOReload != newConfig.BlockIOReload {
		c.BlockIOReload = newConfig.BlockIOReload
		logConfig("blockio_reload", strconv.FormatBool(c.BlockIOReload))
	}

	return nil
}

// ReloadRdtConfig reloads the RDT configuration if changed.
func (c *Config) ReloadRdtConfig(newConfig *Config) error {
	if c.RdtConfigFile != newConfig.RdtConfigFile {
		if err := c.Rdt().Load(newConfig.RdtConfigFile); err != nil {
			return fmt.Errorf("unable to reload rdt_config_file: %w", err)
		}

		c.RdtConfigFile = newConfig.RdtConfigFile
		logConfig("rdt_config_file", c.RdtConfigFile)
	}

	return nil
}

// warnOverriddenMonitorFields warns about every monitor_* option which the
// reloaded config changes for a handler, but which a deprecated conmon,
// conmon_cgroup or conmon_env of the running config still overrides. The
// translation of the monitor fields replaces such an option silently, so the
// reload would otherwise not show why the change takes no effect.
func (c *Config) warnOverriddenMonitorFields(reloaded Runtimes) {
	for name, handler := range reloaded {
		if handler.configuredMonitor == nil {
			continue
		}

		var running monitorFields
		if r, ok := c.Runtimes[name]; ok && r.configuredMonitor != nil {
			running = *r.configuredMonitor
		}

		configured := *handler.configuredMonitor

		for _, option := range []struct {
			name, deprecated string
			overridden       bool
		}{
			{"monitor_path", "conmon", c.Conmon != "" && configured.path != running.path},
			{"monitor_cgroup", "conmon_cgroup", c.ConmonCgroup != "" && configured.cgroup != running.cgroup},
			{"monitor_env", "conmon_env", len(c.ConmonEnv) != 0 && !slices.Equal(configured.env, running.env)},
		} {
			if option.overridden {
				logrus.Warnf(
					"The changed %s of runtime handler %s takes no effect, "+
						"because the deprecated %s of the running config overrides it until a restart",
					option.name, name, option.deprecated,
				)
			}
		}
	}
}

// ReloadRuntimes reloads the runtimes configuration if changed.
//
// It validates copies of the new runtime handlers and publishes them
// afterwards, because the validation fills fields like the conmon-rs features,
// resolves the default of stream_websockets and translates the monitor fields.
// Concurrent CRI calls must not see a handler which is only partly validated.
// The validated copies get compared with the running handlers, which the
// validation on the start of the server filled the same way, so a reload of an
// unchanged configuration publishes nothing. Like on the start of the server, a
// failed translation of the monitor fields of any handler fails the whole
// reload.
func (c *Config) ReloadRuntimes(newConfig *Config) error {
	// The copy keeps the stream_enable_tls of the running streaming server,
	// which does not support a live reload, for the default of
	// stream_websockets. It also keeps the cgroup manager and the deprecated
	// conmon, conmon_cgroup and conmon_env of the running config, which may
	// come from the command line, for the translation of the monitor fields.
	validated := c.RuntimeConfig
	validated.DefaultRuntime = newConfig.DefaultRuntime

	// Only a value which the reloaded config sets counts as a change, because
	// the running one may come from the command line.
	for _, option := range []struct {
		name    string
		changed bool
	}{
		{"conmon", newConfig.Conmon != "" && newConfig.Conmon != c.Conmon},
		{"conmon_cgroup", newConfig.ConmonCgroup != "" && newConfig.ConmonCgroup != c.ConmonCgroup},
		{"conmon_env", newConfig.ConmonEnv != nil && !slices.Equal(newConfig.ConmonEnv, c.ConmonEnv)},
	} {
		if option.changed {
			logrus.Warnf(
				"The deprecated %s does not change on a config reload, it needs a restart. "+
					"Use the monitor_* options of the runtime handlers instead",
				option.name,
			)
		}
	}

	validated.Runtimes = make(Runtimes, len(newConfig.Runtimes))
	for name, handler := range newConfig.Runtimes {
		handlerCopy := *handler

		// A handler keeps its seccomp profile if the profile does not load
		// again, as long as its path stays the same.
		if running, ok := c.Runtimes[name]; ok && running.SeccompProfile == handler.SeccompProfile {
			handlerCopy.seccompConfig = running.seccompConfig
		}

		validated.Runtimes[name] = &handlerCopy
	}

	if err := validated.ValidateDefaultRuntime(); err != nil {
		return fmt.Errorf("unable to reload runtimes: %w", err)
	}

	if err := validated.ValidateRuntimes(); err != nil {
		return fmt.Errorf("unable to reload runtimes: %w", err)
	}

	// Like RuntimeConfig.Validate on the start of the server, which
	// translates the monitor fields after the validation of the handlers. It
	// resolves the conmon path and sets the conmon manager of the copy, which
	// gets published together with the handlers.
	if err := validated.TranslateMonitorFields(true); err != nil {
		return fmt.Errorf("unable to reload runtimes: %w", err)
	}

	c.warnOverriddenMonitorFields(validated.Runtimes)

	for name, handler := range validated.Runtimes {
		if handler.seccompConfig == nil {
			continue
		}

		// A kept profile is in use and has its notifier path already.
		if running, ok := c.Runtimes[name]; ok && running.seccompConfig == handler.seccompConfig {
			continue
		}

		handler.seccompConfig.SetNotifierPath(
			filepath.Join(filepath.Dir(c.Listen), "seccomp"),
		)
	}

	runtimesChanged := !RuntimesEqual(c.Runtimes, validated.Runtimes)
	if !runtimesChanged && c.DefaultRuntime == validated.DefaultRuntime {
		return nil
	}

	if runtimesChanged {
		logrus.Infof("Updating runtime configuration")
	}

	if c.DefaultRuntime != validated.DefaultRuntime {
		logConfig("default_runtime", validated.DefaultRuntime)
	}

	c.setRuntimeHandlers(validated.Runtimes, validated.DefaultRuntime, validated.conmonManager)

	// Publish the validated runtime configuration as a single atomic
	// snapshot, which is the state observed by the runtime consumers.
	// Concurrent readers therefore never observe a runtime table with a
	// mismatching default runtime or any other intermediate state, and a
	// failed reload cannot leave the shared configuration half-applied.
	c.publishRuntimeSnapshot()

	return nil
}
