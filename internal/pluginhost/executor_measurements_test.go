package pluginhost

import (
	"context"
	"math"
	"strconv"
	"strings"
	"testing"

	coreusage "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginapi"
)

func TestPluginMeasurementsScopeLimitAndCopies(t *testing.T) {
	zero := 0.0
	m := &executorMeasurements{pluginID: "plugin"}
	m.observe(
		[]pluginapi.UsageMeasurement{
			{Name: "invalid..name", Value: &zero}, {Name: "missing"},
			{Name: "x", Value: new(math.Inf(1))}, {Name: "x", Value: new(math.NaN())},
			{Name: ":bad", Value: &zero}, {Name: "a b", Value: &zero},
			{Name: strings.Repeat("x", 129), Value: &zero}, {Name: "bad", Value: &zero, Unit: "a\nb"},
			{Name: "first", Value: new(1.0)}, {Name: "plugin:first", Value: &zero},
		}, false,
	)
	zero = 3
	for i := range 40 {
		m.observe([]pluginapi.UsageMeasurement{{Name: strconv.Itoa(i), Value: new(float64(i))}}, false)
	}
	record := coreusage.Record{Detail: coreusage.Detail{Measurements: m.finish()}}
	copied := pluginUsageDetail(record, "")
	values := copied.MeasurementSlice()
	if len(values) != 32 || values[0].Name != "plugin:first" || *values[0].Value != 0 ||
		values[31].Name != "plugin:30" {
		t.Fatalf("incorrect measurements: %+v", values)
	}
	*values[0].Value = 1
	if *(*copied.Measurements)[0].Value != 0 {
		t.Fatal("snapshot shares the caller's measurement")
	}
	*(*copied.Measurements)[0].Value = 2
	if *(*record.Detail.Measurements)[0].Value != 0 {
		t.Fatal("usage callback changed the source record")
	}
}

func TestStreamRejectsRetiredInstanceBeforeCleanup(t *testing.T) {
	owner := &hostCallbackInstance{id: 1}
	ctx := withHostCallbackInstance(withHostCallbackPluginID(t.Context(), "owner"), owner)
	bridge := newStreamBridge()
	id, _, cleanup := bridge.open(ctx)
	defer cleanup()
	other := withHostCallbackInstance(ctx, &hostCallbackInstance{id: owner.id})
	if err := bridge.closeOwned(other, id, nil, nil); err == nil {
		t.Fatal("a replacement sharing the old handle closed the stream")
	}
	owner.closed.Store(true)
	if err := bridge.emit(ctx, id, pluginapi.ExecutorStreamChunk{Payload: []byte("late")}); err == nil {
		t.Fatal("retired plugin emitted a chunk")
	}
	if err := bridge.closeOwned(ctx, id, nil, nil); err == nil {
		t.Fatal("retired plugin closed a stream")
	}
}

func TestStreamMeasurementsOnlyAcceptedForActiveOwner(t *testing.T) {
	m := &executorMeasurements{pluginID: "owner"}
	ctx := context.WithValue(withHostCallbackPluginID(t.Context(), "owner"), executorMeasurementsKey{}, m)
	bridge := newStreamBridge()
	id, _, cleanup := bridge.open(ctx)
	defer cleanup()
	items := []pluginapi.UsageMeasurement{{Name: "units", Value: new(1.5)}}
	if err := bridge.closeOwned(withHostCallbackPluginID(ctx, "other"), id, nil, items); err == nil {
		t.Fatal("accepted another plugin's stream measurements")
	}
	if m.finish() != nil {
		t.Fatal("another plugin updated the execution")
	}
	if err := bridge.closeOwned(ctx, id, nil, items); err == nil {
		t.Fatal("accepted measurements after publication")
	}
	cleanup()
	if err := bridge.closeOwned(ctx, id, nil, items); err == nil {
		t.Fatal("accepted measurements on a retired stream")
	}
}
