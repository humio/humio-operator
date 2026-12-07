package versions

import (
	"strings"

	"github.com/humio/humio-operator/internal/helpers"
)

const (
	defaultHelperImageVersion  = "humio/humio-operator-helper:0.37.0"
	defaultHumioImageVersion   = "humio/humio-core:1.258.4"
	oldSupportedHumioVersion   = "humio/humio-core:1.246.5"
	upgradeJumpHumioVersion    = "humio/humio-core:1.252.3"
	oldUnsupportedHumioVersion = "humio/humio-core:1.5.22"

	upgradeHelperImageVersion = "humio/humio-operator-helper:master"

	upgradePatchBestEffortOldVersion = "humio/humio-core:1.252.2"
	upgradePatchBestEffortNewVersion = "humio/humio-core:1.252.3"

	upgradeRollingBestEffortVersionJumpOldVersion = "humio/humio-core:1.246.5"
	upgradeRollingBestEffortVersionJumpNewVersion = "humio/humio-core:1.258.4"

	sidecarWaitForGlobalImageVersion = "alpine:20260805"

	mockHTTPServerImageVersion = "hashicorp/http-echo:0.2.3"

	defaultPDFRenderServiceImage = "humio/pdf-render-service:0.1.30--build-184--sha-6048f06f305e6477f057a5909196cc667e5a1c4e"

	dummyImageSuffix = "-dummy"
)

func DefaultHelperImageVersion() string {
	version := []string{defaultHelperImageVersion}
	if helpers.UseDummyImage() {
		version = append(version, dummyImageSuffix)
	}
	return strings.Join(version, "")
}
func DefaultHumioImageVersion() string {
	version := []string{defaultHumioImageVersion}
	if helpers.UseDummyImage() {
		version = append(version, dummyImageSuffix)
	}
	return strings.Join(version, "")
}
func OldSupportedHumioVersion() string {
	version := []string{oldSupportedHumioVersion}
	if helpers.UseDummyImage() {
		version = append(version, dummyImageSuffix)
	}
	return strings.Join(version, "")
}
func UpgradeJumpHumioVersion() string {
	version := []string{upgradeJumpHumioVersion}
	if helpers.UseDummyImage() {
		version = append(version, dummyImageSuffix)
	}
	return strings.Join(version, "")
}
func OldUnsupportedHumioVersion() string {
	version := []string{oldUnsupportedHumioVersion}
	if helpers.UseDummyImage() {
		version = append(version, dummyImageSuffix)
	}
	return strings.Join(version, "")
}
func UpgradeHelperImageVersion() string {
	version := []string{upgradeHelperImageVersion}
	if helpers.UseDummyImage() {
		version = append(version, dummyImageSuffix)
	}
	return strings.Join(version, "")
}
func UpgradePatchBestEffortOldVersion() string {
	version := []string{upgradePatchBestEffortOldVersion}
	if helpers.UseDummyImage() {
		version = append(version, dummyImageSuffix)
	}
	return strings.Join(version, "")
}
func UpgradePatchBestEffortNewVersion() string {
	version := []string{upgradePatchBestEffortNewVersion}
	if helpers.UseDummyImage() {
		version = append(version, dummyImageSuffix)
	}
	return strings.Join(version, "")
}
func UpgradeRollingBestEffortVersionJumpOldVersion() string {
	version := []string{upgradeRollingBestEffortVersionJumpOldVersion}
	if helpers.UseDummyImage() {
		version = append(version, dummyImageSuffix)
	}
	return strings.Join(version, "")
}
func UpgradeRollingBestEffortVersionJumpNewVersion() string {
	version := []string{upgradeRollingBestEffortVersionJumpNewVersion}
	if helpers.UseDummyImage() {
		version = append(version, dummyImageSuffix)
	}
	return strings.Join(version, "")
}
func SidecarWaitForGlobalImageVersion() string {
	return sidecarWaitForGlobalImageVersion
}

func MockHTTPServerImage() string {
	return mockHTTPServerImageVersion
}

func DefaultPDFRenderServiceImage() string {
	// In dummy-image mode, prefer a locally built dummy HTTP server image that
	// our CI preloads into kind. This ensures probes succeed without pulling
	// external images.
	if helpers.UseDummyImage() {
		// This image is built from images/logscale-dummy and preloaded by the
		// e2e harness. It serves HTTP on HUMIO_PORT which we set in the controller.
		return "humio/humio-core:dummy"
	}
	return defaultPDFRenderServiceImage
}
