package store

import (
	"bytes"
	"errors"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
)

var errConfigMirrorChanged = errors.New("configuration changed during storage synchronization")

type configMirrorSnapshot struct {
	config.FileSnapshot
}

func configMirrorError(err error) error {
	if errors.Is(err, config.ErrConfigFileChanged) {
		return errConfigMirrorChanged
	}
	return err
}

func readConfigMirror(path string) (configMirrorSnapshot, error) {
	base, err := config.ReadConfigMirrorFile(path)
	return configMirrorSnapshot{base}, configMirrorError(err)
}

func (base configMirrorSnapshot) seed(template string, optional bool) ([]byte, *config.Config, error) {
	candidate := base
	if !candidate.Exists() && template != "" {
		var err error
		candidate, err = readConfigMirror(template)
		if err != nil {
			return nil, nil, err
		}
	}
	if !candidate.Exists() && !optional {
		return nil, nil, errors.New("initial configuration file or template is required")
	}
	return config.PrepareRemoteConfig(candidate.Data, optional)
}

func (base configMirrorSnapshot) install(path string, data []byte) error {
	release, err := base.LockIfUnchanged(path)
	if err != nil {
		return configMirrorError(err)
	}
	defer release()
	if bytes.Equal(base.Data, data) && (base.Exists() || data == nil) {
		return nil
	}
	return writeAuthFile(path, data)
}
