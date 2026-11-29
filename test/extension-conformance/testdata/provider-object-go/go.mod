module example.com/provider-object-go

go 1.27.0

require (
	github.com/MichaelKinsy/PiG v0.8.1-0.20261129115638-3fa677f2add5
	github.com/MichaelKinsy/PiG/extensions/sdk v0.8.1-0.20261129115638-3fa677f2add5
)

replace github.com/MichaelKinsy/PiG => ../../../..

replace github.com/MichaelKinsy/PiG/extensions/sdk => ../../../../extensions/sdk
