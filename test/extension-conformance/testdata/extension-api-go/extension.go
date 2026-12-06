package extensionapi

import (
	sdk "github.com/Pi-in-Go/PiG/extensions/sdk"
	"github.com/Pi-in-Go/PiG/test/extension-conformance/testfixture/extensionapi"
)

func Extension() *sdk.Extension { return extensionapi.Extension() }
