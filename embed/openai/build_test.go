package openai_test

import "testing"

// The build of a driver that takes no pictures is the one of a driver that could not take them: a host keeps the build beside every
// vector. This value was printed by the driver of v0.36.0.
func TestTheBuildWithoutPicturesIsAsBefore(t *testing.T) {
	const want = "embed-openai-1-0b7eb2535f714c1d/" + bgeM3Space
	_, c := driver(t, options("http://127.0.0.1:1", ""))
	if got := capabilities(t, c).GetBuild(); got != want {
		t.Errorf("build %s, want %s", got, want)
	}
}
