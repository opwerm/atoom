package memory

import (
	"context"
	"time"

	"atoom.id/common/call"
	"atoom.id/driver"
	"atoom.id/socket"
	"atoom.id/store/gen/atoom/store/v1alpha1/storev1alpha1connect"
)

// EntryName is the name of the driver's entry in a registry: the driver's id (docs/packages.md).
const EntryName = "store-memory"

// EntrySettings are the settings of the entry (record 0037, rule 3): Options, with durations as text such as "30s".
type EntrySettings struct {
	SweepInterval string `json:"sweepInterval"`
	Retention     string `json:"retention"`
	AllowRestore  bool   `json:"allowRestore"`
}

// Entry is the driver as a registry binds it (package driver, record 0037), in process, with its sweeper beside it. Each Open makes a
// store of its own, and the returned close drops what it holds.
func Entry() driver.Entry[storev1alpha1connect.ItemServiceClient] {
	return driver.Entry[storev1alpha1connect.ItemServiceClient]{Name: EntryName, Port: "store", Open: openEntry}
}

func openEntry(ctx context.Context, settings driver.Settings) (storev1alpha1connect.ItemServiceClient, func(), error) {
	e, err := driver.Decode[EntrySettings](settings)
	if err != nil {
		return nil, nil, err
	}
	o := Options{AllowRestore: e.AllowRestore}
	for _, d := range []struct {
		name, text string
		to         *time.Duration
	}{{"sweepInterval", e.SweepInterval, &o.SweepInterval}, {"retention", e.Retention, &o.Retention}} {
		if d.text == "" {
			continue
		}
		if *d.to, err = time.ParseDuration(d.text); err != nil {
			return nil, nil, driver.SettingsError("%s is not a duration", d.name)
		}
	}
	s, err := New(o)
	if err != nil {
		return nil, nil, driver.SettingsError("%v", err)
	}
	sweeping, cancel := context.WithCancel(context.WithoutCancel(ctx))
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.RunSweeper(sweeping)
	}()
	client, stop := socket.InProcess(s.Handler())
	return storev1alpha1connect.NewItemServiceClient(client, "http://store", call.ClientOptions()...), func() {
		stop()
		cancel()
		<-done
	}, nil
}
