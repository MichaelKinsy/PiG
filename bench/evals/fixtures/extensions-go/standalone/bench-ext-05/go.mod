module example.com/benchext10/standalone/bench-ext-05

go 1.26

// Pig resolves the SDK requirement to the version-matched staged SDK at build time.
require (
	example.com/benchext10 v0.8.0
	github.com/MichaelKinsy/PiG/extensions/sdk v0.8.1-0.20261129115638-3fa677f2add5
)

replace example.com/benchext10 => ../..
