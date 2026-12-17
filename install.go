package main

import (
	"bytes"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
)

//go:embed config.template.yaml
var defaults []byte

//go:embed wg-endpoint-manager.service
var unit []byte

//go:embed wg-quick-cache.conf.example
var cacheDropIn []byte

const executable = "/usr/local/sbin/wg-endpoint-manager"
const service = "wg-endpoint-manager.service"
const unitPath = "/etc/systemd/system/" + service
const dropPath = "/etc/systemd/system/wg-quick@wg0.service.d/50-wg-endpoint-cache.conf"

func installFile(path string, data []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".wg-install-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err == nil {
		err = f.Chmod(mode)
	}
	if err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// The unattended installer manages only its own defaults. Do not silently
// enable live switching on an existing custom/observation setup.
func checkDestination(path string, want []byte) (bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("not a regular file: %s", path)
	}
	current, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	if !bytes.Equal(current, want) {
		return false, fmt.Errorf("existing file differs; review before installing: %s", path)
	}
	return true, nil
}

func installService() error {
	if runtime.GOOS != "linux" || os.Geteuid() != 0 {
		return errors.New("run with sudo on Linux")
	}
	if _, err := os.Stat("/run/systemd/system"); err != nil {
		return errors.New("systemd is required")
	}
	os.Setenv("PATH", "/usr/sbin:/usr/bin:/sbin:/bin")
	systemctl, err := exec.LookPath("systemctl")
	if err != nil {
		return err
	}
	ctl := func(args ...string) error {
		cmd := exec.Command(systemctl, args...)
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		return cmd.Run()
	}
	if err := exec.Command(systemctl, "cat", "--no-pager", "wg-quick@wg0.service").Run(); err != nil {
		return errors.New("wg-quick@wg0 unit not found")
	}
	if _, err := os.Stat("/sys/class/net/wg0"); err == nil && exec.Command(systemctl, "is-active", "--quiet", "wg-quick@wg0.service").Run() != nil {
		return errors.New("wg0 already exists outside active wg-quick@wg0; not starting a second manager")
	}
	_, statErr := os.Lstat(defaultConfig)
	configExists := statErr == nil
	if !configExists && !errors.Is(statErr, os.ErrNotExist) {
		return statErr
	}
	c, err := readConfig(defaultConfig)
	if err != nil {
		return err
	}
	if c.WireGuard != defaultWG || c.Interface != "wg0" || !c.StartupOnly || c.target.IsValid() {
		return errors.New("existing configuration differs from automatic startup mode; review config.yaml before installing")
	}
	serviceExists, err := checkDestination(unitPath, unit)
	if err != nil {
		return err
	}
	dropExists, err := checkDestination(dropPath, cacheDropIn)
	if err != nil {
		return err
	}
	if _, err = os.Lstat(executable); err == nil && !serviceExists {
		return fmt.Errorf("existing program at %s; review before installing", executable)
	}
	binary, err := os.ReadFile("/proc/self/exe")
	if err != nil {
		return err
	}
	if !configExists {
		if err = os.MkdirAll(filepath.Dir(defaultConfig), 0700); err != nil {
			return err
		}
		if err = installFile(defaultConfig, defaults, 0600); err != nil {
			return err
		}
	}
	if err = installFile(executable, binary, 0755); err != nil {
		return err
	}
	if !serviceExists {
		if err = installFile(unitPath, unit, 0644); err != nil {
			return err
		}
	}
	if !dropExists && c.Host != "" {
		if err = installFile(dropPath, cacheDropIn, 0644); err != nil {
			return err
		}
	}
	for _, args := range [][]string{{"daemon-reload"}, {"enable", service}, {"restart", service}} {
		if err = ctl(args...); err != nil {
			return fmt.Errorf("systemctl %v: %w", args, err)
		}
	}
	fmt.Println("Installed and started. Check: journalctl -u wg-endpoint-manager -b -n 20 --no-pager")
	if c.Host == "" {
		fmt.Println("Numeric Endpoint: DNS failover requires a hostname or additional fallback_ips.")
	}
	return nil
}
