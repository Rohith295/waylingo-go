# waylingo-go

Go bindings for [Waylingo](https://github.com/Rohith295/waylingo): one trip request
in plain words goes in ("Drive to Utrecht, coffee halfway"), a route with the stops
placed along it comes out as GeoJSON. A language model writes a plan, and TomTom or
HERE route it and find the places.

CI builds this repository from the main Waylingo repository; do not edit it here.
Issues and pull requests go to [Rohith295/waylingo](https://github.com/Rohith295/waylingo).

## Install

```bash
go get github.com/Rohith295/waylingo-go
```

The package wraps Waylingo's Rust library through cgo, so it needs `CGO_ENABLED=1`
(the default when a C compiler is installed) and one of these platforms:

* macOS 12 or later, on Apple silicon or Intel
* Linux on x86_64 or arm64, with glibc 2.35 or later

The prebuilt library for each platform is in `lib/` and is linked into your binary,
so nothing else needs to be installed where the program runs.

## Use

```go
import waylingo "github.com/Rohith295/waylingo-go"

app, err := waylingo.NewWaylingo(waylingo.WaylingoConfig{
	MapProvider: waylingo.MapProviderTomtom,
	Llm:         waylingo.LlmBackendAnthropic{},
}, tomtomKey, &anthropicKey, nil)
if err != nil {
	return err
}
defer app.Destroy()

out, err := app.PlanBlocking(waylingo.TripInput{
	Query:           "Drive to Utrecht, coffee halfway",
	CurrentLocation: &waylingo.LatLng{Lat: 52.37, Lng: 4.89},
})
```

Create one `Waylingo` per set of keys and reuse it from any goroutine. Every call
returns when the trip is done; `PlanBlocking` runs on the calling thread, `Plan`
on Waylingo's own async runtime.

The API is the same as in Python, Swift and Kotlin, so the
[documentation](https://rohith295.github.io/waylingo/bindings.html) applies here too.

## Versions

Tags match Waylingo's releases: `v0.1.2` here is Waylingo 0.1.2.

## License

MIT or Apache-2.0, at your option.
