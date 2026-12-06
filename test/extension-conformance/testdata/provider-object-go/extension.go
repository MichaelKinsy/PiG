package providerobject

import (
	sdk "github.com/Pi-in-Go/PiG/extensions/sdk"
	"github.com/Pi-in-Go/PiG/test/extension-conformance/testfixture/providerobject"
)

func Extension() *sdk.Extension { return providerobject.Extension() }
