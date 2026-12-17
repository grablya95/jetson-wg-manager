package main

import (
	"bytes"
	"crypto/sha256"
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

// Only migrate the exact defaults shipped by the previous installer.
// A customized startup-only configuration must never be silently replaced.
func previousDefaults(data []byte) bool {
	return fmt.Sprintf("%x", sha256.Sum256(data)) == "92ba8ca2526c40b70a735ec5392d97b040480083e0a8299ea47abc0fa8d4de90"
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
	_, wgConfErr := os.Stat(defaultWG)
	if wgConfErr != nil && !errors.Is(wgConfErr, os.ErrNotExist) {
		return wgConfErr
	}
	hasWGConf := wgConfErr == nil
	info, statErr := os.Lstat(defaultConfig)
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return statErr
	}
	configExists := statErr == nil
	var original []byte
	selected := defaults
	if configExists {
		if !info.Mode().IsRegular() {
			return errors.New("config.yaml must be a regular file")
		}
		original, err = os.ReadFile(defaultConfig)
		if err != nil {
			return err
		}
		if !previousDefaults(original) {
			selected = original
		}
	}
	var c Config
	if hasWGConf {
		c, err = parseConfig(selected)
		if err != nil {
			return err
		}
		if c.WireGuard != defaultWG || c.Interface != "wg0" || c.Mode != "watchdog" || c.target.IsValid() {
			return errors.New("custom config preserved: for watchdog remove startup_only and set mode: watchdog in config.yaml")
		}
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
	if previousDefaults(original) {
		backup := defaultConfig + ".pre-watchdog"
		exists, e := checkDestination(backup, original)
		if e != nil {
			return e
		}
		if !exists {
			if e := installFile(backup, original, 0600); e != nil {
				return e
			}
		}
		fmt.Println("Migrating original configuration to watchdog. Backup:", backup)
	}
	// The new binary understands both templates, the old one cannot read mode.
	if err = installFile(executable, binary, 0755); err != nil {
		return err
	}
	if !configExists || previousDefaults(original) {
		if err = os.MkdirAll(filepath.Dir(defaultConfig), 0700); err != nil {
			return err
		}
		if err = installFile(defaultConfig, defaults, 0600); err != nil {
			return err
		}
	}
	if !serviceExists {
		if err = installFile(unitPath, unit, 0644); err != nil {
			return err
		}
	}
	if !dropExists && (!hasWGConf || c.Host != "") {
		if err = installFile(dropPath, cacheDropIn, 0644); err != nil {
			return err
		}
	}
	steps := [][]string{{"daemon-reload"}, {"enable", service}}
	if hasWGConf {
		steps = append(steps, []string{"restart", service})
	} else {
		steps = append(steps, []string{"enable", "wg-quick@wg0.service"})
	}
	for _, args := range steps {
		if err = ctl(args...); err != nil {
			return fmt.Errorf("systemctl %v: %w", args, err)
		}
	}
	if !hasWGConf {
		fmt.Println("Watchdog installed and enabled (waiting for /etc/wireguard/wg0.conf).")
		fmt.Println("Next: create /etc/wireguard/wg0.conf (chmod 600) and run: sudo systemctl start wg-endpoint-manager")
		return nil
	}
	fmt.Println("Watchdog installed and started. Check: journalctl -u wg-endpoint-manager -b -n 20 --no-pager")
	if c.Host == "" {
		fmt.Println("Numeric Endpoint: DNS failover requires a hostname or additional fallback_ips.")
	}
	return nil
}
