package image

// For conformance_test.go, which is outside of this package: the conformance kit
// itself makes disk images for the container backends that mount them.
var (
	FakeFactory = newFake().factory
	TestConfig  = config
)
