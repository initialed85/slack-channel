package main

// A minimal freedesktop Secret Service client (GNOME keyring, KeePassXC, ...): enough to read the password Chrome
// keeps there for its cookie key on Linux. Talking D-Bus directly means no secret-tool / libsecret-tools to install.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/godbus/dbus/v5"
)

// sessionBus connects to the session bus, falling back to the desktop session's socket under /run/user/<uid> when
// DBUS_SESSION_BUS_ADDRESS isn't set (e.g. over ssh while the user is logged in at the desktop).
func sessionBus() (*dbus.Conn, error) {
	if os.Getenv("DBUS_SESSION_BUS_ADDRESS") == "" {
		if sock := fmt.Sprintf("/run/user/%d/bus", os.Getuid()); isSocket(sock) {
			return dbus.Connect("unix:path=" + sock)
		}
	}
	return dbus.ConnectSessionBus()
}

func isSocket(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.Mode()&os.ModeSocket != 0
}

// secretServiceLookup returns the secret of the first unlocked item matching attrs.
func secretServiceLookup(attrs map[string]string) (string, error) {
	conn, err := sessionBus()
	if err != nil {
		return "", fmt.Errorf("connect to the D-Bus session bus: %w", err)
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	const iface = "org.freedesktop.Secret"
	svc := conn.Object("org.freedesktop.secrets", "/org/freedesktop/secrets")

	var unlocked, locked []dbus.ObjectPath
	if err := svc.CallWithContext(ctx, iface+".Service.SearchItems", 0, attrs).Store(&unlocked, &locked); err != nil {
		return "", fmt.Errorf("search the Secret Service (is a keyring running?): %w", err)
	}
	if len(unlocked) == 0 {
		if len(locked) > 0 {
			return "", errors.New("the keyring holding it is locked")
		}
		return "", fmt.Errorf("no item with %v", attrs)
	}

	var ignored dbus.Variant
	var session dbus.ObjectPath
	if err := svc.CallWithContext(ctx, iface+".Service.OpenSession", 0, "plain", dbus.MakeVariant("")).Store(&ignored, &session); err != nil {
		return "", fmt.Errorf("open a Secret Service session: %w", err)
	}
	defer conn.Object("org.freedesktop.secrets", session).CallWithContext(ctx, iface+".Session.Close", 0)

	var secret struct {
		Session     dbus.ObjectPath
		Parameters  []byte
		Value       []byte
		ContentType string
	}
	if err := conn.Object("org.freedesktop.secrets", unlocked[0]).CallWithContext(ctx, iface+".Item.GetSecret", 0, session).Store(&secret); err != nil {
		return "", fmt.Errorf("get the secret: %w", err)
	}
	return string(secret.Value), nil
}
