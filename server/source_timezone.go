package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	_ "time/tzdata"
)

func tokscaleBucketTimezoneLocation() *time.Location {
	path := tokscaleSettingsPath()
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var settings struct {
		Scanner struct {
			BucketTimezone string `json:"bucketTimezone"`
		} `json:"scanner"`
	}
	if err := json.Unmarshal(data, &settings); err != nil {
		return nil
	}
	name := strings.TrimSpace(settings.Scanner.BucketTimezone)
	if name == "" || name == "Local" {
		return nil
	}
	location, err := time.LoadLocation(name)
	if err != nil || location.String() != name {
		return nil
	}
	return location
}

func tokscaleSettingsPath() string {
	if dir := os.Getenv("TOKSCALE_CONFIG_DIR"); strings.TrimSpace(dir) != "" {
		return filepath.Join(dir, "settings.json")
	}
	if runtime.GOOS == "darwin" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		return filepath.Join(home, ".config", "tokscale", "settings.json")
	}
	config, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(config, "tokscale", "settings.json")
}
