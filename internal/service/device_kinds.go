package service

import "strings"

// Device kind keys are the shared pictogram catalog used by the web panel and
// the Android app, for LAN devices and for account avatars alike. They are
// stored verbatim in the client record, so a key added on one platform must be
// added here before any client can save it.
const (
	DeviceKindUser    = "user"
	DeviceKindPC      = "pc"
	DeviceKindLaptop  = "laptop"
	DeviceKindPhone   = "phone"
	DeviceKindTablet  = "tablet"
	DeviceKindWatch   = "watch"
	DeviceKindTV      = "tv"
	DeviceKindServer  = "server"
	DeviceKindRouter  = "router"
	DeviceKindPrinter = "printer"
	DeviceKindCamera  = "camera"
	DeviceKindIoT     = "iot"
	DeviceKindSpeaker = "speaker"
	DeviceKindHome    = "home"
	DeviceKindAC      = "ac"
	DeviceKindHeating = "heating"
	DeviceKindMedia   = "media"
	DeviceKindCar     = "car"
	DeviceKindEV      = "ev"
	DeviceKindVacuum  = "vacuum"
	DeviceKindConsole = "console"
	DeviceKindNAS     = "nas"
	DeviceKindOther   = "other"
)

// DeviceKinds lists the catalog in display order. The web and Android pickers
// render this order, with "user" only offered for account avatars.
var DeviceKinds = []string{
	DeviceKindPC,
	DeviceKindLaptop,
	DeviceKindPhone,
	DeviceKindTablet,
	DeviceKindWatch,
	DeviceKindTV,
	DeviceKindServer,
	DeviceKindRouter,
	DeviceKindPrinter,
	DeviceKindCamera,
	DeviceKindIoT,
	DeviceKindSpeaker,
	DeviceKindHome,
	DeviceKindAC,
	DeviceKindHeating,
	DeviceKindMedia,
	DeviceKindCar,
	DeviceKindEV,
	DeviceKindVacuum,
	DeviceKindConsole,
	DeviceKindNAS,
	DeviceKindOther,
}

var deviceKindSet = func() map[string]struct{} {
	set := make(map[string]struct{}, len(DeviceKinds)+1)
	set[DeviceKindUser] = struct{}{}
	for _, kind := range DeviceKinds {
		set[kind] = struct{}{}
	}
	return set
}()

// NormalizeDeviceKind canonicalises a pictogram key. Empty is always valid: it
// clears the choice and restores the default icon. The returned string is the
// value to store.
func NormalizeDeviceKind(kind string) (string, bool) {
	kind = strings.ToLower(strings.TrimSpace(kind))
	if kind == "" {
		return "", true
	}
	if _, ok := deviceKindSet[kind]; !ok {
		return "", false
	}
	return kind, true
}
