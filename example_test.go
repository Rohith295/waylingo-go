package waylingo_test

import (
	"fmt"
	"os"

	waylingo "github.com/Rohith295/waylingo-go"
)

// Plans a trip and prints the stops. Needs a TomTom key and an Anthropic key.
func Example() {
	mapKey, llmKey := os.Getenv("TOMTOM_API_KEY"), os.Getenv("ANTHROPIC_API_KEY")
	app, err := waylingo.NewWaylingo(waylingo.WaylingoConfig{
		MapProvider: waylingo.MapProviderTomtom,
		Llm:         waylingo.LlmBackendAnthropic{},
	}, mapKey, &llmKey, nil)
	if err != nil {
		fmt.Println(err)
		return
	}
	defer app.Destroy()

	out, err := app.PlanBlocking(waylingo.TripInput{
		Query:           "Drive to Utrecht, coffee halfway",
		CurrentLocation: &waylingo.LatLng{Lat: 52.37, Lng: 4.89},
	})
	if err != nil {
		fmt.Println(err)
		return
	}
	if out.Status == waylingo.TripStatusFailed {
		fmt.Println(*out.ErrorCode, *out.ErrorMessage)
		return
	}
	for _, s := range out.Stops {
		fmt.Println(s.Pick.Name, s.Pick.Position.Lat, s.Pick.Position.Lng)
	}
	// out.Geojson is the whole result: pass it to RerouteBlocking to change a stop.
}
