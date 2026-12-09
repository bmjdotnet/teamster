package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bmjdotnet/teamster/internal/config"
)

// channelHome points $HOME at a scratch dir so config.Load reads exactly the
// teamster.yaml the installer wrote, which is how hookd finds it.
func channelHome(t *testing.T, prior string) (basedir string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, k := range []string{"TEAMSTER_MAILBOX_SUBSCRIBE", "TEAMSTER_MAILBOX_WAKE", "TEAMSTER_MAILBOX_WAKE_MOD"} {
		t.Setenv(k, "")
	}
	basedir = filepath.Join(home, "teamster")
	if prior != "" {
		etc := filepath.Join(basedir, "etc")
		if err := os.MkdirAll(etc, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(etc, "teamster.yaml"), []byte(prior), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return basedir
}

func loadedChannel(t *testing.T) config.Config {
	t.Helper()
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	return cfg
}

func yamlText(t *testing.T, basedir string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(basedir, "etc", "teamster.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestMailboxChannel_OnIsWhatHookdReads(t *testing.T) {
	basedir := channelHome(t, "")
	if c := loadedChannel(t); c.Mailbox.Subscribe.Enabled || c.Mailbox.Wake.Mod {
		t.Fatalf("control: hookd's own defaults must have the channel off, got subscribe=%v mod=%v", c.Mailbox.Subscribe.Enabled, c.Mailbox.Wake.Mod)
	}
	writeYAMLConfig(yamlParams{basedir: basedir, mailboxChannel: "on"})
	c := loadedChannel(t)
	if !c.Mailbox.Subscribe.Enabled {
		t.Errorf("mailbox.subscribe.enabled not on after --mailbox-channel=on\n%s", yamlText(t, basedir))
	}
	if !c.Mailbox.Wake.Mod {
		t.Errorf("mailbox.wake.mod not on after --mailbox-channel=on\n%s", yamlText(t, basedir))
	}
}

func TestMailboxChannel_OffTurnsBothOffAgain(t *testing.T) {
	basedir := channelHome(t, "")
	writeYAMLConfig(yamlParams{basedir: basedir, mailboxChannel: "on"})
	writeYAMLConfig(yamlParams{basedir: basedir, mailboxChannel: "off"})
	c := loadedChannel(t)
	if c.Mailbox.Subscribe.Enabled || c.Mailbox.Wake.Mod {
		t.Fatalf("off must clear both keys, got subscribe=%v mod=%v\n%s", c.Mailbox.Subscribe.Enabled, c.Mailbox.Wake.Mod, yamlText(t, basedir))
	}
}

func TestMailboxChannel_UnsetKeepsWhatIsThere(t *testing.T) {
	prior := "hookd:\n  mode: systemd\n  port: 9125\nenv: production\nmailbox:\n  subscribe:\n    enabled: true\n    hold_seconds: 33\n  wake:\n    mod: true\n    cc_socket: false\n"
	basedir := channelHome(t, prior)
	writeYAMLConfig(yamlParams{basedir: basedir})
	c := loadedChannel(t)
	if !c.Mailbox.Subscribe.Enabled || !c.Mailbox.Wake.Mod {
		t.Fatalf("an install without the flag must keep the channel on\n%s", yamlText(t, basedir))
	}
	if c.Mailbox.Subscribe.HoldSeconds != 33 {
		t.Errorf("operator's subscribe.hold_seconds lost: %d\n%s", c.Mailbox.Subscribe.HoldSeconds, yamlText(t, basedir))
	}
	if c.Mailbox.Wake.CCSocket {
		t.Errorf("operator's wake.cc_socket: false lost\n%s", yamlText(t, basedir))
	}
}

func TestMailboxChannel_FlagKeepsTheOperatorsOtherKeys(t *testing.T) {
	prior := "hookd:\n  mode: systemd\n  port: 9125\nenv: production\nmailbox:\n  subscribe:\n    hold_seconds: 33\n  wake:\n    cc_socket: false\n"
	basedir := channelHome(t, prior)
	writeYAMLConfig(yamlParams{basedir: basedir, mailboxChannel: "on"})
	c := loadedChannel(t)
	if !c.Mailbox.Subscribe.Enabled || !c.Mailbox.Wake.Mod {
		t.Fatalf("channel not on\n%s", yamlText(t, basedir))
	}
	if c.Mailbox.Subscribe.HoldSeconds != 33 || c.Mailbox.Wake.CCSocket {
		t.Fatalf("turning the channel on dropped the operator's other keys\n%s", yamlText(t, basedir))
	}
}

func TestMailboxChannel_PlainFreshInstallWritesNoEmptyBlocks(t *testing.T) {
	basedir := channelHome(t, "")
	writeYAMLConfig(yamlParams{basedir: basedir})
	got := yamlText(t, basedir)
	if strings.Contains(got, "subscribe") || strings.Contains(got, "wake:") {
		t.Fatalf("a plain install must not grow empty subscribe/wake blocks:\n%s", got)
	}
	if c := loadedChannel(t); c.Mailbox.Subscribe.Enabled || c.Mailbox.Wake.Mod {
		t.Fatal("a plain install must leave the channel off")
	}
}
