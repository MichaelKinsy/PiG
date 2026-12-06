module example.com/plan-mode

go 1.26

require (
	github.com/Pi-in-Go/PiG/extensions/sdk v0.9.0
	golang.org/x/text v0.41.0
)

replace github.com/Pi-in-Go/PiG/extensions/sdk => ../../../extensions/sdk
