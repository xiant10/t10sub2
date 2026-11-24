package service

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
)

func TestPluginManagerRefusesInstallEnableAndStartWhenDisabled(t *testing.T) {
	m := &PluginManager{cfg: &config.Config{}} // plugins.enabled defaults to false

	if _, err := m.Install(context.Background(), strings.NewReader("x"), nil); !errors.Is(err, ErrPluginsDisabled) {
		t.Fatalf("Install err = %v, want ErrPluginsDisabled", err)
	}
	if _, err := m.Enable(context.Background(), 1, true, 100); !errors.Is(err, ErrPluginsDisabled) {
		t.Fatalf("Enable err = %v, want ErrPluginsDisabled", err)
	}
	if _, err := m.newRuntime(context.Background(), &PluginInstallation{}); !errors.Is(err, ErrPluginsDisabled) {
		t.Fatalf("newRuntime err = %v, want ErrPluginsDisabled", err)
	}
}
