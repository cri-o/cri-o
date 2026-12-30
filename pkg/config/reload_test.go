package config_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"

	conmonrsClient "github.com/containers/conmon-rs/pkg/client"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/sirupsen/logrus"
	"go.podman.io/common/pkg/apparmor"

	"github.com/cri-o/cri-o/pkg/config"
)

// The actual test suite.
var _ = t.Describe("Config", func() {
	BeforeEach(beforeEach)

	t.Describe("Reload", func() {
		modifyDefaultConfig := func(old, updated string) {
			filePath := t.MustTempFile("config")
			Expect(sut.ToFile(filePath)).To(Succeed())
			Expect(sut.UpdateFromFile(context.Background(), filePath)).To(Succeed())

			read, err := os.ReadFile(filePath)
			Expect(err).ToNot(HaveOccurred())

			newContents := strings.ReplaceAll(string(read), old, updated)
			err = os.WriteFile(filePath, []byte(newContents), 0)
			Expect(err).ToNot(HaveOccurred())
		}

		It("should apply the reload overrides after the config files", func() {
			// Given
			modifyDefaultConfig(
				`log_level = "info"`,
				`log_level = "warn"`,
			)
			sut.SetReloadOverrides(func(c *config.Config) error {
				Expect(c.LogLevel).To(Equal("warn"))

				c.LogLevel = "debug"

				return nil
			})

			// When
			err := sut.Reload(context.Background())

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(sut.LogLevel).To(Equal("debug"))
		})

		It("should fail if the reload overrides fail", func() {
			// Given
			filePath := t.MustTempFile("config")
			Expect(sut.ToFile(filePath)).To(Succeed())
			Expect(sut.UpdateFromFile(context.Background(), filePath)).To(Succeed())

			sut.SetReloadOverrides(func(*config.Config) error {
				return errors.New("failed")
			})

			// When
			err := sut.Reload(context.Background())

			// Then
			Expect(err).To(HaveOccurred())
		})

		It("should succeed without any config change", func() {
			// Given
			filePath := t.MustTempFile("config")
			Expect(sut.ToFile(filePath)).To(Succeed())
			Expect(sut.UpdateFromFile(context.Background(), filePath)).To(Succeed())

			// When
			err := sut.Reload(context.Background())

			// Then
			Expect(err).ToNot(HaveOccurred())
		})

		It("should fail with invalid log_level", func() {
			// Given
			modifyDefaultConfig(
				`log_level = "info"`,
				`log_level = "invalid"`,
			)

			// When
			err := sut.Reload(context.Background())

			// Then
			Expect(err).To(HaveOccurred())
		})

		It("should fail with invalid pause_image_auth_file", func() {
			// Given
			modifyDefaultConfig(
				`pause_image_auth_file = ""`,
				`pause_image_auth_file = "`+invalidPath+`"`,
			)

			// When
			err := sut.Reload(context.Background())

			// Then
			Expect(err).To(HaveOccurred())
		})

		It("should not fail with invalid seccomp_profile path", func() {
			// Given
			modifyDefaultConfig(
				`seccomp_profile = ""`,
				`seccomp_profile = "`+invalidPath+`"`,
			)

			// When
			err := sut.Reload(context.Background())

			// Then
			Expect(err).ToNot(HaveOccurred())
		})
	})

	t.Describe("ReloadLogLevel", func() {
		It("should succeed without any config change", func() {
			// Given
			// When
			err := sut.ReloadLogLevel(sut)

			// Then
			Expect(err).ToNot(HaveOccurred())
		})

		It("should succeed with config change", func() {
			// Given
			const newLogLevel = "fatal"

			newConfig := defaultConfig()
			newConfig.LogLevel = newLogLevel

			// When
			err := sut.ReloadLogLevel(newConfig)

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(sut.LogLevel).To(Equal(newLogLevel))
		})

		It("should fail with invalid log_level", func() {
			// Given
			newConfig := defaultConfig()
			newConfig.LogLevel = invalid

			// When
			err := sut.ReloadLogLevel(newConfig)

			// Then
			Expect(err).To(HaveOccurred())
		})
	})

	t.Describe("ReloadLogFilter", func() {
		It("should succeed without any config change", func() {
			// Given
			// When
			err := sut.ReloadLogFilter(sut)

			// Then
			Expect(err).ToNot(HaveOccurred())
		})

		It("should succeed with config change", func() {
			// Given
			const newLogFilter = "fatal"

			newConfig := defaultConfig()
			newConfig.LogFilter = newLogFilter

			// When
			err := sut.ReloadLogFilter(newConfig)

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(sut.LogFilter).To(Equal(newLogFilter))
		})

		It("should fail with invalid log_filter", func() {
			// Given
			newConfig := defaultConfig()
			newConfig.LogFilter = "("

			// When
			err := sut.ReloadLogFilter(newConfig)

			// Then
			Expect(err).To(HaveOccurred())
		})
	})

	t.Describe("ReloadPauseImage", func() {
		It("should succeed without any config change", func() {
			// Given
			// When
			err := sut.ReloadPauseImage(sut)

			// Then
			Expect(err).ToNot(HaveOccurred())
		})

		It("should succeed with pause_image change", func() {
			// Given
			const newPauseImage = "my-pause"

			newConfig := defaultConfig()
			newConfig.PauseImage = newPauseImage

			// When
			err := sut.ReloadPauseImage(newConfig)

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(sut.PauseImage).To(Equal(newPauseImage))
		})

		It("should fail with invalid pause_image change", func() {
			// Given
			const newPauseImage = "//THIS=is!invalid"

			newConfig := defaultConfig()
			newConfig.PauseImage = newPauseImage

			// When
			err := sut.ReloadPauseImage(newConfig)

			// Then
			Expect(err).To(HaveOccurred())
		})

		It("should succeed with pause_command change", func() {
			// Given
			const newPauseCommand = "/new-pause"

			newConfig := defaultConfig()
			newConfig.PauseCommand = newPauseCommand

			// When
			err := sut.ReloadPauseImage(newConfig)

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(sut.PauseCommand).To(Equal(newPauseCommand))
		})

		It("should succeed with pause_image_auth_file change", func() {
			// Given
			newConfig := defaultConfig()
			newConfig.PauseImageAuthFile = validFilePath

			// When
			err := sut.ReloadPauseImage(newConfig)

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(sut.PauseImageAuthFile).To(Equal(validFilePath))
		})

		It("should fail with invalid pause_image_auth_file", func() {
			// Given
			newConfig := defaultConfig()
			newConfig.PauseImageAuthFile = invalidPath

			// When
			err := sut.ReloadPauseImage(newConfig)

			// Then
			Expect(err).To(HaveOccurred())
		})
	})

	t.Describe("ReloadRegistries", func() {
		It("should succeed to reload registries", func() {
			// Given
			// When
			err := sut.ReloadRegistries()

			// Then
			Expect(err).ToNot(HaveOccurred())
		})

		It("should fail if registries file does not exist", func() {
			// Given
			sut.SystemContext.SystemRegistriesConfPath = invalidPath

			// When
			err := sut.ReloadRegistries()

			// Then
			Expect(err).To(HaveOccurred())
		})

		It("should fail if registries file is invalid", func() {
			// Given
			regConf := t.MustTempFile("reload-registries")
			Expect(os.WriteFile(regConf, []byte("invalid"), 0o755)).To(Succeed())
			sut.SystemContext.SystemRegistriesConfPath = regConf

			// When
			err := sut.ReloadRegistries()

			// Then
			Expect(err).To(HaveOccurred())
		})
	})

	t.Describe("ReloadSeccompProfile", func() {
		It("should succeed without any config change", func() {
			// Given
			// When
			err := sut.ReloadSeccompProfile(sut)

			// Then
			Expect(err).ToNot(HaveOccurred())
		})

		It("should succeed with config change", func() {
			// Given
			filePath := t.MustTempFile("seccomp")
			Expect(os.WriteFile(filePath, []byte(`{}`), 0o644)).To(Succeed())

			newConfig := defaultConfig()
			newConfig.SeccompProfile = filePath

			// When
			err := sut.ReloadSeccompProfile(newConfig)

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(sut.SeccompProfile).To(Equal(filePath))
		})

		It("should not fail with invalid seccomp_profile path", func() {
			// Given
			newConfig := defaultConfig()
			newConfig.SeccompProfile = invalidPath

			// When
			err := sut.ReloadSeccompProfile(newConfig)

			// Then
			Expect(err).ToNot(HaveOccurred())
		})

		It("should reload the seccomp baseline profile", func() {
			// Given
			filePath := t.MustTempFile("baseline")
			Expect(
				os.WriteFile(filePath, []byte(`{"defaultAction": "SCMP_ACT_ERRNO"}`), 0o644),
			).To(Succeed())

			newConfig := defaultConfig()
			newConfig.SeccompBaselineProfile = filePath

			// When
			err := sut.ReloadSeccompProfile(newConfig)

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(sut.SeccompBaselineProfile).To(Equal(filePath))
		})

		It("should fail with an invalid seccomp baseline profile", func() {
			if sut.Seccomp().IsDisabled() {
				Skip("seccomp is disabled")
			}

			// Given
			filePath := t.MustTempFile("baseline")
			Expect(
				os.WriteFile(filePath, []byte(`{"defaultAction": "SCMP_ACT_WRONG"}`), 0o644),
			).To(Succeed())

			newConfig := defaultConfig()
			newConfig.SeccompBaselineProfile = filePath

			// When
			err := sut.ReloadSeccompProfile(newConfig)

			// Then
			Expect(err).To(HaveOccurred())
			Expect(sut.SeccompBaselineProfile).To(BeEmpty())
		})

		It("should keep the runtime handlers if the baseline fails to load", func() {
			if sut.Seccomp().IsDisabled() {
				Skip("seccomp is disabled")
			}

			// Given
			Expect(sut.ReloadSeccompProfile(sut)).To(Succeed())

			profile := t.MustTempFile("seccomp")
			Expect(os.WriteFile(profile, []byte(`{"defaultAction": "SCMP_ACT_LOG"}`), 0o644)).
				To(Succeed())

			handler := &config.RuntimeHandler{
				RuntimePath:    filepath.Join(t.EnsureRuntimeDeps(), config.DefaultRuntime),
				SeccompProfile: profile,
			}
			Expect(handler.Validate("own")).To(Succeed())

			sut.Runtimes["own"] = handler
			previous := handler.RuntimeSeccomp()

			baseline := t.MustTempFile("baseline")
			Expect(os.WriteFile(baseline, []byte(`{"defaultAction": "SCMP_ACT_WRONG"}`), 0o644)).
				To(Succeed())

			newConfig := defaultConfig()
			newConfig.SeccompBaselineProfile = baseline

			// When
			err := sut.ReloadSeccompProfile(newConfig)

			// Then
			Expect(err).To(HaveOccurred())
			Expect(sut.Runtimes["own"].RuntimeSeccomp()).To(BeIdenticalTo(previous))
			Expect(sut.OCISeccompProfilesSupported()).To(BeTrue())
		})
	})

	t.Describe("ReloadRuntimes with the seccomp profiles of the handlers", func() {
		var profile string

		BeforeEach(func() {
			if sut.Seccomp().IsDisabled() {
				Skip("seccomp is disabled")
			}

			profile = t.MustTempFile("seccomp")
			Expect(os.WriteFile(profile, []byte(`{"defaultAction": "SCMP_ACT_LOG"}`), 0o644)).
				To(Succeed())

			handler := &config.RuntimeHandler{
				RuntimePath:    filepath.Join(t.EnsureRuntimeDeps(), config.DefaultRuntime),
				SeccompProfile: profile,
			}
			Expect(handler.Validate("own")).To(Succeed())

			sut.Runtimes["own"] = handler
		})

		It("should apply a new baseline to unchanged handlers", func() {
			// Given
			baseline := t.MustTempFile("baseline")
			Expect(os.WriteFile(baseline, []byte(`{"defaultAction": "SCMP_ACT_ERRNO"}`), 0o644)).
				To(Succeed())

			newConfig := defaultConfig()
			newConfig.SeccompBaselineProfile = baseline
			newConfig.Runtimes = sut.Runtimes
			Expect(sut.ReloadSeccompProfile(newConfig)).To(Succeed())

			// When
			err := sut.ReloadRuntimes(newConfig)

			// Then
			Expect(err).ToNot(HaveOccurred())

			handlerSeccomp := sut.Runtimes["own"].RuntimeSeccomp()
			Expect(handlerSeccomp.Profile().DefaultAction).To(BeEquivalentTo("SCMP_ACT_LOG"))
			Expect(
				handlerSeccomp.BaselineProfile().DefaultAction,
			).To(BeEquivalentTo("SCMP_ACT_ERRNO"))
		})

		It("should keep the published handlers if their seccomp profiles are unchanged", func() {
			// Given
			// A freshly parsed config has no loaded seccomp profiles.
			newConfig := defaultConfig()
			newConfig.Runtimes = config.Runtimes{
				config.DefaultRuntime: sut.Runtimes[config.DefaultRuntime],
				"own": &config.RuntimeHandler{
					RuntimePath:    sut.Runtimes["own"].RuntimePath,
					SeccompProfile: profile,
				},
			}
			Expect(sut.ReloadRuntimes(newConfig)).To(Succeed())

			published := sut.Runtimes["own"]

			// When
			err := sut.ReloadRuntimes(newConfig)

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(sut.Runtimes["own"]).To(BeIdenticalTo(published))
		})

		It("should keep the previous profile of a handler that does not load", func() {
			// Given
			previous := sut.Runtimes["own"].RuntimeSeccomp()

			Expect(os.Remove(profile)).To(Succeed())

			newConfig := defaultConfig()
			newConfig.Runtimes = sut.Runtimes

			// Containers keep using the previous profile during the reload.
			done := make(chan struct{})
			started := make(chan struct{})
			reading := make(chan struct{})

			go func() {
				defer close(reading)

				_ = previous.NotifierPath()

				close(started)

				for {
					select {
					case <-done:
						return
					default:
						_ = previous.NotifierPath()
					}
				}
			}()

			<-started

			// When
			err := sut.ReloadRuntimes(newConfig)

			close(done)
			<-reading

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(sut.Runtimes["own"].RuntimeSeccomp()).To(BeIdenticalTo(previous))
		})

		It("should apply a new baseline to a handler whose profile does not load", func() {
			for name, breakProfile := range map[string]func(){
				"missing": func() { Expect(os.Remove(profile)).To(Succeed()) },
				"invalid": func() { Expect(os.WriteFile(profile, []byte("{"), 0o644)).To(Succeed()) },
			} {
				By(name)

				// Given
				Expect(os.WriteFile(profile, []byte(`{"defaultAction": "SCMP_ACT_LOG"}`), 0o644)).
					To(Succeed())

				newConfig := defaultConfig()
				newConfig.Runtimes = sut.Runtimes
				Expect(sut.ReloadSeccompProfile(newConfig)).To(Succeed())
				Expect(sut.ReloadRuntimes(newConfig)).To(Succeed())
				Expect(
					sut.Runtimes["own"].RuntimeSeccomp().BaselineProfile().DefaultAction,
				).To(BeEquivalentTo("SCMP_ACT_LOG"))

				baseline := t.MustTempFile("baseline")
				Expect(
					os.WriteFile(baseline, []byte(`{"defaultAction": "SCMP_ACT_ERRNO"}`), 0o644),
				).
					To(Succeed())

				newConfig.SeccompBaselineProfile = baseline

				breakProfile()

				// When
				Expect(sut.ReloadSeccompProfile(newConfig)).To(Succeed())
				err := sut.ReloadRuntimes(newConfig)

				// Then
				Expect(err).ToNot(HaveOccurred())

				handlerSeccomp := sut.Runtimes["own"].RuntimeSeccomp()
				Expect(handlerSeccomp.Profile().DefaultAction).To(BeEquivalentTo("SCMP_ACT_LOG"))
				Expect(
					handlerSeccomp.BaselineProfile().DefaultAction,
				).To(BeEquivalentTo("SCMP_ACT_ERRNO"))
				Expect(handlerSeccomp.NotifierPath()).To(Equal(sut.Seccomp().NotifierPath()))
			}
		})
	})

	t.Describe("ReloadAppArmorProfile", func() {
		BeforeEach(func() {
			if !apparmor.IsEnabled() {
				Skip("AppArmor is disabled")
			}
		})

		It("should succeed without any config change", func() {
			// Given
			// When
			err := sut.ReloadAppArmorProfile(sut)

			// Then
			Expect(err).ToNot(HaveOccurred())
		})

		It("should succeed with config change", func() {
			// Given
			const profile = "unconfined"

			newConfig := defaultConfig()
			newConfig.ApparmorProfile = profile

			// When
			err := sut.ReloadAppArmorProfile(newConfig)

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(sut.ApparmorProfile).To(Equal(profile))
		})
	})

	t.Describe("ReloadRuntimes", func() {
		var existingRuntimePath string

		BeforeEach(func() {
			existingRuntimePath = filepath.Join(t.EnsureRuntimeDeps(), config.DefaultRuntime)
		})

		It("should succeed without any config change", func() {
			// Given
			// When
			err := sut.ReloadRuntimes(sut)

			// Then
			Expect(err).ToNot(HaveOccurred())
		})

		It("should fail for invalid default_runtime", func() {
			// Given
			defaultRuntime := sut.Runtimes[config.DefaultRuntime]
			newConfig := &config.Config{}
			newConfig.DefaultRuntime = "invalid"

			// When
			err := sut.ReloadRuntimes(newConfig)

			// Then
			Expect(err).To(HaveOccurred())
			Expect(sut.DefaultRuntime).To(Equal(config.DefaultRuntime))
			Expect(sut.Runtimes).To(HaveLen(1))
			Expect(sut.Runtimes[config.DefaultRuntime]).To(BeIdenticalTo(defaultRuntime))
		})

		It("should keep the runtimes if a new one fails the validation", func() {
			// Given
			defaultRuntime := sut.Runtimes[config.DefaultRuntime]
			newConfig := &config.Config{}
			newConfig.Runtimes = config.Runtimes{
				config.DefaultRuntime: {RuntimePath: invalidPath},
			}

			// When
			err := sut.ReloadRuntimes(newConfig)

			// Then
			Expect(err).To(HaveOccurred())
			Expect(sut.Runtimes).To(HaveLen(1))
			Expect(sut.Runtimes[config.DefaultRuntime]).To(BeIdenticalTo(defaultRuntime))
		})

		It("should add a new runtime", func() {
			// Given
			newRuntimeHandler := &config.RuntimeHandler{
				RuntimePath:                  existingRuntimePath,
				PrivilegedWithoutHostDevices: true,
			}
			newConfig := &config.Config{}
			newConfig.Runtimes = make(config.Runtimes)
			newConfig.Runtimes["new"] = newRuntimeHandler

			// When
			err := sut.ReloadRuntimes(newConfig)

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(sut.Runtimes).To(HaveKey("new"))
			Expect(sut.Runtimes["new"].PrivilegedWithoutHostDevices).To(BeTrue())
		})

		It("should keep the seccomp baseline profile for a new runtime", func() {
			if sut.Seccomp().IsDisabled() {
				Skip("seccomp is disabled")
			}

			// Given
			baseline := t.MustTempFile("baseline")
			Expect(os.WriteFile(baseline, []byte(`{"defaultAction": "SCMP_ACT_ERRNO"}`), 0o644)).
				To(Succeed())

			profile := t.MustTempFile("seccomp")
			Expect(os.WriteFile(profile, []byte(`{"defaultAction": "SCMP_ACT_LOG"}`), 0o644)).
				To(Succeed())

			newConfig := defaultConfig()
			newConfig.SeccompBaselineProfile = baseline
			Expect(sut.ReloadSeccompProfile(newConfig)).To(Succeed())

			newConfig.Runtimes = maps.Clone(sut.Runtimes)

			newConfig.Runtimes["new"] = &config.RuntimeHandler{
				RuntimePath:    existingRuntimePath,
				SeccompProfile: profile,
			}

			// When
			err := sut.ReloadRuntimes(newConfig)

			// Then
			Expect(err).ToNot(HaveOccurred())

			handlerSeccomp := sut.Runtimes["new"].RuntimeSeccomp()
			Expect(handlerSeccomp.Profile().DefaultAction).To(BeEquivalentTo("SCMP_ACT_LOG"))
			Expect(
				handlerSeccomp.BaselineProfile().DefaultAction,
			).To(BeEquivalentTo("SCMP_ACT_ERRNO"))
		})

		It("should change the default runtime", func() {
			// Given
			sut.Runtimes["existing"] = &config.RuntimeHandler{
				RuntimePath: existingRuntimePath,
			}
			newConfig := &config.Config{}
			newConfig.Runtimes = sut.Runtimes
			newConfig.DefaultRuntime = "existing"

			// When
			err := sut.ReloadRuntimes(newConfig)

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(sut.DefaultRuntime).To(Equal("existing"))
		})

		It("should replace the default runtime together with the runtimes", func() {
			// Given
			newConfig := &config.Config{}
			newConfig.Runtimes = config.Runtimes{
				"renamed": {RuntimePath: existingRuntimePath},
			}
			newConfig.DefaultRuntime = "renamed"

			done := make(chan struct{})
			readerDone := make(chan struct{})

			// A concurrent CRI call which resolves the default handler.
			go func() {
				defer GinkgoRecover()
				defer close(readerDone)

				for {
					select {
					case <-done:
						return
					default:
						runtimes, defaultRuntime := sut.RuntimeHandlers()
						Expect(runtimes).To(HaveKey(defaultRuntime))
					}
				}
			}()

			// When
			err := sut.ReloadRuntimes(newConfig)

			close(done)
			<-readerDone

			// Then
			Expect(err).ToNot(HaveOccurred())

			runtimes, defaultRuntime := sut.RuntimeHandlers()
			Expect(defaultRuntime).To(Equal("renamed"))
			Expect(runtimes).To(HaveLen(1))
			Expect(runtimes).To(HaveKey("renamed"))
		})

		It("should overwrite existing runtime", func() {
			// Given
			existingRuntime := &config.RuntimeHandler{
				RuntimePath: existingRuntimePath,
			}
			sut.Runtimes["existing"] = existingRuntime

			newRuntime := &config.RuntimeHandler{
				RuntimePath:                  existingRuntimePath,
				PrivilegedWithoutHostDevices: true,
			}
			newConfig := &config.Config{}
			newConfig.Runtimes = make(config.Runtimes)
			newConfig.Runtimes["existing"] = newRuntime

			// When
			err := sut.ReloadRuntimes(newConfig)

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(sut.Runtimes).To(HaveKey("existing"))
			Expect(sut.Runtimes["existing"].PrivilegedWithoutHostDevices).To(BeTrue())
		})

		It("should inherit runtime config", func() {
			// Given
			newRuntime := &config.RuntimeHandler{
				RuntimePath:           invalidPath,
				InheritDefaultRuntime: true,
			}
			defaultRuntime := &config.RuntimeHandler{
				RuntimePath: existingRuntimePath,
			}
			newConfig := &config.Config{}
			newConfig.DefaultRuntime = "default"
			newConfig.Runtimes = make(config.Runtimes)
			newConfig.Runtimes["default"] = defaultRuntime
			newConfig.Runtimes["new"] = newRuntime

			// When
			err := sut.ReloadRuntimes(newConfig)

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(sut.Runtimes).To(HaveKey("new"))
			Expect(sut.Runtimes["new"].RuntimePath).To(Equal(existingRuntimePath))
		})

		Context("with monitor fields", func() {
			var newConfig *config.Config

			// defaultMonitorCgroup is the monitor cgroup of a handler
			// without one after the translation of the monitor fields.
			defaultMonitorCgroup := func() string {
				if sut.CgroupManager().IsSystemd() {
					return "system.slice"
				}

				return ""
			}

			BeforeEach(func() {
				// The fresh config puts a new fake conmon into $PATH, which
				// the running config has to resolve as well.
				newConfig = defaultConfig()

				// Like RuntimeConfig.Validate on the start of the server.
				Expect(sut.ValidateRuntimes()).To(Succeed())
				Expect(sut.TranslateMonitorFields(true)).To(Succeed())
				Expect(sut.Runtimes[config.DefaultRuntime].MonitorPath).NotTo(BeEmpty())
				Expect(sut.ConmonSupportsSync()).To(BeTrue())
			})

			It("should keep the published runtimes if the reloaded config is unchanged", func() {
				// Given
				published := sut.Runtimes[config.DefaultRuntime]
				monitorPath := published.MonitorPath
				monitorCgroup := published.MonitorCgroup

				// When
				err := sut.ReloadRuntimes(newConfig)

				// Then
				Expect(err).ToNot(HaveOccurred())
				Expect(sut.Runtimes[config.DefaultRuntime]).To(BeIdenticalTo(published))
				Expect(published.MonitorPath).To(Equal(monitorPath))
				Expect(published.MonitorCgroup).To(Equal(monitorCgroup))
			})

			It("should translate the monitor fields of changed runtimes", func() {
				// Given
				published := sut.Runtimes[config.DefaultRuntime]

				// A conmon which does not support sync.
				conmon := filepath.Join(t.MustTempDir("conmon"), "conmon")
				Expect(os.WriteFile(
					conmon, []byte("#!/bin/sh\necho 'conmon version 2.0.10'"), 0o755,
				)).To(Succeed())

				newConfig.Runtimes[config.DefaultRuntime].MonitorPath = conmon
				newConfig.Runtimes[config.DefaultRuntime].MonitorCgroup = ""

				// When
				err := sut.ReloadRuntimes(newConfig)

				// Then
				Expect(err).ToNot(HaveOccurred())

				handler := sut.Runtimes[config.DefaultRuntime]
				Expect(handler).NotTo(BeIdenticalTo(published))
				Expect(handler.MonitorPath).To(Equal(conmon))
				Expect(handler.MonitorCgroup).To(Equal(defaultMonitorCgroup()))
				Expect(sut.ConmonSupportsSync()).To(BeFalse())
			})

			It("should replace the conmon manager while CRI calls read it", func() {
				// Given
				conmon := filepath.Join(t.MustTempDir("conmon"), "conmon")
				Expect(os.WriteFile(
					conmon, []byte("#!/bin/sh\necho 'conmon version 2.0.10'"), 0o755,
				)).To(Succeed())

				newConfig.Runtimes[config.DefaultRuntime].MonitorPath = conmon

				done := make(chan struct{})
				readerDone := make(chan struct{})

				// A concurrent container creation which checks the conmon
				// features.
				go func() {
					defer GinkgoRecover()
					defer close(readerDone)

					for {
						select {
						case <-done:
							return
						default:
							_ = sut.ConmonSupportsSync()
							_ = sut.ConmonSupportsLogGlobalSizeMax()
						}
					}
				}()

				// When
				err := sut.ReloadRuntimes(newConfig)

				close(done)
				<-readerDone

				// Then
				Expect(err).ToNot(HaveOccurred())
				Expect(sut.Runtimes[config.DefaultRuntime].MonitorPath).To(Equal(conmon))
				Expect(sut.ConmonSupportsSync()).To(BeFalse())
			})

			It("should warn if the deprecated conmon overrides a changed monitor_path", func() {
				// Given
				var logs bytes.Buffer
				logrus.SetOutput(&logs)
				DeferCleanup(logrus.SetOutput, os.Stderr)
				DeferCleanup(logrus.SetLevel, logrus.GetLevel())
				logrus.SetLevel(logrus.InfoLevel)
				// Other specs leave a log filter hook behind.
				logger := logrus.StandardLogger()
				DeferCleanup(logger.ReplaceHooks, logger.ReplaceHooks(make(logrus.LevelHooks)))

				// Like a conmon from the command line or the previous config.
				sut.Conmon = sut.Runtimes[config.DefaultRuntime].MonitorPath
				Expect(sut.TranslateMonitorFields(true)).To(Succeed())
				published := sut.Runtimes[config.DefaultRuntime]

				conmon := filepath.Join(t.MustTempDir("conmon"), "conmon")
				Expect(os.WriteFile(
					conmon, []byte("#!/bin/sh\necho 'conmon version 2.0.10'"), 0o755,
				)).To(Succeed())

				// When
				Expect(sut.ReloadRuntimes(newConfig)).To(Succeed())

				// Then
				Expect(logs.String()).NotTo(ContainSubstring("monitor_path"))

				// When
				newConfig.Runtimes[config.DefaultRuntime].MonitorPath = conmon
				err := sut.ReloadRuntimes(newConfig)

				// Then
				Expect(err).ToNot(HaveOccurred())
				Expect(sut.Runtimes[config.DefaultRuntime]).To(BeIdenticalTo(published))
				Expect(published.MonitorPath).To(Equal(sut.Conmon))
				Expect(logs.String()).To(ContainSubstring(
					"The changed monitor_path of runtime handler " + config.DefaultRuntime + " takes no effect",
				))
				Expect(logs.String()).NotTo(ContainSubstring("monitor_cgroup"))
			})

			It("should translate the monitor fields of a new runtime", func() {
				// Given
				newConfig.Runtimes["new"] = &config.RuntimeHandler{
					RuntimePath: existingRuntimePath,
				}

				// When
				err := sut.ReloadRuntimes(newConfig)

				// Then
				Expect(err).ToNot(HaveOccurred())
				Expect(sut.Runtimes).To(HaveKey("new"))
				Expect(sut.Runtimes["new"].MonitorPath).To(Equal(
					sut.Runtimes[config.DefaultRuntime].MonitorPath,
				))
				Expect(sut.Runtimes["new"].MonitorCgroup).To(Equal(defaultMonitorCgroup()))
			})

			It("should keep the runtimes if the monitor fields are invalid", func() {
				for name, breakHandler := range map[string]func(*config.RuntimeHandler){
					"monitor_path":   func(h *config.RuntimeHandler) { h.MonitorPath = invalidPath },
					"monitor_cgroup": func(h *config.RuntimeHandler) { h.MonitorCgroup = "invalid" },
				} {
					By(name)

					// Given
					published := sut.Runtimes[config.DefaultRuntime]
					monitorPath := published.MonitorPath

					reloaded := defaultConfig()
					reloaded.Runtimes["new"] = &config.RuntimeHandler{
						RuntimePath: existingRuntimePath,
					}
					breakHandler(reloaded.Runtimes[config.DefaultRuntime])

					// When
					err := sut.ReloadRuntimes(reloaded)

					// Then
					Expect(err).To(HaveOccurred())
					Expect(sut.Runtimes).To(HaveLen(1))
					Expect(sut.Runtimes[config.DefaultRuntime]).To(BeIdenticalTo(published))
					Expect(published.MonitorPath).To(Equal(monitorPath))
					Expect(sut.ConmonSupportsSync()).To(BeTrue())
				}
			})
		})

		Context("with conmon-rs", func() {
			var conmonrs string

			// podRuntime returns a handler which lets conmon-rs serve the
			// streams.
			podRuntime := func() *config.RuntimeHandler {
				return &config.RuntimeHandler{
					RuntimePath:      existingRuntimePath,
					RuntimeType:      config.RuntimeTypePod,
					MonitorPath:      conmonrs,
					StreamWebsockets: new(true),
				}
			}

			// reportVersion lets the fake conmon-rs report the features of
			// the version.
			reportVersion := func(version string, features ...string) {
				Expect(os.WriteFile(conmonrs, []byte(fmt.Sprintf(
					"#!/bin/sh\necho '{ \"version\": %q, \"features\": [%s] }'\n",
					version,
					`"`+strings.Join(features, `", "`)+`"`,
				)), 0o755)).To(Succeed())
			}

			BeforeEach(func() {
				conmonrs = conmonrsFakeBinary("")
				DeferCleanup(os.RemoveAll, conmonrs)

				reportVersion(
					"1.2.0",
					conmonrsClient.FeatureStreamingProtocols,
					conmonrsClient.FeaturePortForward,
				)

				sut.Runtimes["pod"] = podRuntime()
				Expect(sut.Runtimes["pod"].Validate("pod")).To(Succeed())
				Expect(sut.Runtimes["pod"].RuntimeStreamPortForward()).To(BeTrue())
			})

			It("should publish validated runtimes", func() {
				// Given
				reportVersion("1.1.1", "sdnotify")

				newConfig := &config.Config{}
				newConfig.Runtimes = config.Runtimes{
					config.DefaultRuntime: sut.Runtimes[config.DefaultRuntime],
					"pod":                 podRuntime(),
				}

				// When
				err := sut.ReloadRuntimes(newConfig)

				// Then
				Expect(err).ToNot(HaveOccurred())
				Expect(sut.Runtimes["pod"].RuntimeStreamWebsockets()).To(BeFalse())
				Expect(sut.Runtimes["pod"].RuntimeStreamPortForward()).To(BeFalse())
			})

			It("should not modify the published runtimes while validating", func() {
				// Given
				reportVersion("1.1.1", "sdnotify")

				// The handler a running CRI call holds.
				published := sut.Runtimes["pod"]

				newConfig := &config.Config{}
				newConfig.Runtimes = sut.Runtimes
				newConfig.DefaultRuntime = "pod"

				done := make(chan struct{})
				readerDone := make(chan struct{})

				go func() {
					defer GinkgoRecover()
					defer close(readerDone)

					for {
						select {
						case <-done:
							return
						default:
							Expect(published.RuntimeStreamWebsockets()).To(BeTrue())
							Expect(published.RuntimeStreamPortForward()).To(BeTrue())
						}
					}
				}()

				// When
				err := sut.ReloadRuntimes(newConfig)

				close(done)
				<-readerDone

				// Then
				Expect(err).ToNot(HaveOccurred())
				Expect(sut.DefaultRuntime).To(Equal("pod"))
				Expect(sut.Runtimes["pod"]).NotTo(BeIdenticalTo(published))
				Expect(sut.Runtimes["pod"].RuntimeStreamWebsockets()).To(BeFalse())
				Expect(published.RuntimeStreamWebsockets()).To(BeTrue())
				Expect(published.RuntimeStreamPortForward()).To(BeTrue())
			})

			It("should enable streaming websockets by default", func() {
				// Given
				handler := podRuntime()
				handler.StreamWebsockets = nil

				newConfig := &config.Config{}
				newConfig.Runtimes = config.Runtimes{
					config.DefaultRuntime: sut.Runtimes[config.DefaultRuntime],
					"pod":                 handler,
				}

				// When
				err := sut.ReloadRuntimes(newConfig)

				// Then
				Expect(err).ToNot(HaveOccurred())
				Expect(sut.Runtimes["pod"].RuntimeStreamWebsockets()).To(BeTrue())
				Expect(sut.Runtimes["pod"].RuntimeStreamPortForward()).To(BeTrue())
			})

			It("should keep the published runtimes if the reloaded config is unchanged", func() {
				// Given
				// A freshly parsed config leaves stream_websockets unset,
				// which the validation of the running handlers resolved.
				handler := podRuntime()
				handler.StreamWebsockets = nil

				newConfig := &config.Config{}
				newConfig.Runtimes = config.Runtimes{
					config.DefaultRuntime: sut.Runtimes[config.DefaultRuntime],
					"pod":                 handler,
				}
				Expect(sut.ReloadRuntimes(newConfig)).To(Succeed())
				Expect(sut.Runtimes["pod"].RuntimeStreamWebsockets()).To(BeTrue())

				published := sut.Runtimes["pod"]

				// When
				err := sut.ReloadRuntimes(newConfig)

				// Then
				Expect(err).ToNot(HaveOccurred())
				Expect(sut.Runtimes["pod"]).To(BeIdenticalTo(published))
				Expect(handler.StreamWebsockets).To(BeNil())
			})

			It("should keep streaming websockets disabled explicitly", func() {
				// Given
				handler := podRuntime()
				handler.StreamWebsockets = new(false)

				newConfig := &config.Config{}
				newConfig.Runtimes = config.Runtimes{
					config.DefaultRuntime: sut.Runtimes[config.DefaultRuntime],
					"pod":                 handler,
				}

				// When
				err := sut.ReloadRuntimes(newConfig)

				// Then
				Expect(err).ToNot(HaveOccurred())
				Expect(sut.Runtimes["pod"].RuntimeStreamWebsockets()).To(BeFalse())
			})

			It("should ignore the stream_enable_tls of the reloaded config", func() {
				// Given
				handler := podRuntime()
				handler.StreamWebsockets = nil

				newConfig := &config.Config{}
				newConfig.StreamEnableTLS = true
				newConfig.Runtimes = config.Runtimes{
					config.DefaultRuntime: sut.Runtimes[config.DefaultRuntime],
					"pod":                 handler,
				}

				// When
				err := sut.ReloadRuntimes(newConfig)

				// Then
				Expect(err).ToNot(HaveOccurred())
				Expect(sut.Runtimes["pod"].RuntimeStreamWebsockets()).To(BeTrue())
				Expect(sut.Runtimes["pod"].RuntimeStreamPortForward()).To(BeTrue())
			})

			It("should not enable streaming websockets by default with stream_enable_tls", func() {
				// Given
				// Like Config.Validate on the start of the server.
				sut.SetStreamEnableTLS(true)

				handler := podRuntime()
				handler.StreamWebsockets = nil

				newConfig := &config.Config{}
				newConfig.Runtimes = config.Runtimes{
					config.DefaultRuntime: sut.Runtimes[config.DefaultRuntime],
					"pod":                 handler,
				}

				// When
				err := sut.ReloadRuntimes(newConfig)

				// Then
				Expect(err).ToNot(HaveOccurred())
				Expect(sut.Runtimes["pod"].RuntimeStreamWebsockets()).To(BeFalse())
				Expect(sut.Runtimes["pod"].RuntimeStreamPortForward()).To(BeFalse())
			})
		})
	})

	t.Describe("ReloadPinnedImages", func() {
		It(
			"should update PinnedImages with newConfig's PinnedImages if they are different",
			func() {
				sut.PinnedImages = []string{"image1", "image4", "image3"}
				newConfig := &config.Config{}
				newConfig.PinnedImages = []string{"image5"}
				sut.ReloadPinnedImages(newConfig)
				Expect(sut.PinnedImages).To(Equal([]string{"image5"}))
			},
		)

		It(
			"should not update PinnedImages if they are the same as newConfig's PinnedImages",
			func() {
				sut.PinnedImages = []string{"image1", "image2", "image3"}
				newConfig := &config.Config{}
				newConfig.PinnedImages = []string{"image1", "image2", "image3"}
				sut.ReloadPinnedImages(newConfig)
				Expect(sut.PinnedImages).To(Equal([]string{"image1", "image2", "image3"}))
			},
		)
	})
})
