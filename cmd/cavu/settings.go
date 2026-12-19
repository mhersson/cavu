package main

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/mhersson/cavu/internal/engine"
)

func init() {
	commands["settings"] = command{
		summary: "settings set KEY VALUE [KEY VALUE ...] | settings show: set one or more settings, or print them all",
		run:     runSettings,
	}
}

const settingsUsage = "cavu settings set KEY VALUE [KEY VALUE ...] [--data-dir DIR]\n       cavu settings show [--data-dir DIR]"

func runSettings(ctx context.Context, args []string, _ io.Reader, stdout, stderr io.Writer) error {
	f := newVerbFlags(settingsUsage, stderr)

	switch {
	case len(args) > 0 && args[0] == "set":
		return settingsSet(ctx, f, args[1:])
	case len(args) > 0 && args[0] == "show":
		return settingsShow(ctx, f, args[1:], stdout)
	}

	return f.helpOr(args)
}

func settingsSet(ctx context.Context, f verbFlags, args []string) error {
	n := 0
	for n < len(args) && !strings.HasPrefix(args[n], "-") {
		n += 2
	}

	kv, err := f.parse(args, n)
	if err != nil {
		return err
	}

	if len(kv) == 0 {
		return f.usageError()
	}

	values := map[string]string{}

	for pair := range slices.Chunk(kv, 2) {
		if flag, _, _ := strings.Cut(pair[1], "="); flag == "--data-dir" || flag == "-data-dir" {
			return f.usageError()
		}

		if _, ok := values[pair[0]]; ok {
			return fmt.Errorf("setting %s given twice", pair[0])
		}

		if err := engine.CheckSetting(pair[0], pair[1]); err != nil {
			return err
		}

		values[pair[0]] = pair[1]
	}

	a, err := f.open(ctx)
	if err != nil {
		return err
	}
	defer a.close()

	return engine.ChangeSettings(ctx, a.store, a.vault, values, nil, nil)
}

// settingsShow leaves out private state such as the saved Claude mode.
func settingsShow(ctx context.Context, f verbFlags, args []string, stdout io.Writer) error {
	if _, err := f.parse(args, 0); err != nil {
		return err
	}

	a, err := f.open(ctx)
	if err != nil {
		return err
	}
	defer a.close()

	all, err := a.store.Settings(ctx)
	if err != nil {
		return err
	}

	keys := append(engine.SettableKeys(), "instance_id")
	slices.Sort(keys)

	for _, k := range keys {
		if value, ok := all[k]; ok {
			fmt.Fprintf(stdout, "%s=%s\n", k, value)
		}
	}

	return nil
}
