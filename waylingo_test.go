package waylingo

import (
	"errors"
	"testing"
)

// Offline checks, the same as the Python and Kotlin ones: the library loads, bad
// input is rejected with the documented errors, and an unreachable LLM is a typed
// failure. No network, no keys.

func ptr[T any](v T) *T { return &v }

func TestInvalidConfig(t *testing.T) {
	if Version() == "" {
		t.Fatal("empty version")
	}
	cfg := WaylingoConfig{MapProvider: MapProviderTomtom, Llm: LlmBackendAnthropic{}}
	if _, err := NewWaylingo(cfg, "", ptr("llm-key"), nil); !errors.Is(err, ErrWaylingoErrorInvalidConfig) {
		t.Fatalf("empty map key: got %v", err)
	}
	if _, err := NewWaylingo(cfg, "map-key", nil, nil); !errors.Is(err, ErrWaylingoErrorInvalidConfig) {
		t.Fatalf("no LLM key: got %v", err)
	}
}

func TestRerouteRejectsOtherDocuments(t *testing.T) {
	cfg := WaylingoConfig{MapProvider: MapProviderTomtom, Llm: LlmBackendAnthropic{}}
	app, err := NewWaylingo(cfg, "map-key", ptr("llm-key"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Destroy()
	if _, err := app.RerouteBlocking("{}", Choices{}, nil); !errors.Is(err, ErrWaylingoErrorIncompatibleResult) {
		t.Fatalf("got %v", err)
	}
}

func TestParseReportsAnUnreachableLlm(t *testing.T) {
	app, err := NewWaylingo(WaylingoConfig{
		MapProvider: MapProviderTomtom,
		Llm:         LlmBackendOpenAiCompatible{BaseUrl: "http://127.0.0.1:9/v1", Model: "m"},
	}, "map-key", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Destroy()
	trip := TripInput{Query: "Drive to Utrecht", CurrentLocation: &LatLng{Lat: 52.37, Lng: 4.89}}
	for name, parse := range map[string]func(TripInput) (ParseOutput, error){
		"blocking": app.ParseBlocking,
		"async":    app.Parse,
	} {
		out, err := parse(trip)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if out.Status != ParseStatusFailed || out.ErrorCode == nil ||
			*out.ErrorCode != ErrorCodeLlmUnreachable || out.PlanJson != nil {
			t.Fatalf("%s: got %+v", name, out)
		}
	}
}
