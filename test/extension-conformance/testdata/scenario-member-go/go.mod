module example.com/scenario-member-go

go 1.27.0

require (
	github.com/Pi-in-Go/PiG v0.9.0
	github.com/Pi-in-Go/PiG/extensions/sdk v0.9.0
)

replace github.com/Pi-in-Go/PiG => ../../../..

replace github.com/Pi-in-Go/PiG/extensions/sdk => ../../../../extensions/sdk
