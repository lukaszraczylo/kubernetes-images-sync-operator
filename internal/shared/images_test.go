package shared

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func parsed(t *testing.T, namespace string, images ...string) ContainersList {
	t.Helper()
	list := ContainersList{}
	for _, image := range images {
		c, err := ProcessContainerName(image)
		require.NoError(t, err)
		c.ImageNamespace = namespace
		list.Containers = append(list.Containers, c)
	}
	return list
}

// The controller names one ClusterImage per image, tag and digest.
func TestRemoveDuplicatesCountsEachImageOnce(t *testing.T) {
	list := parsed(t, "one", "nginx:latest", "nginx", "redis:7")
	list.Containers = append(list.Containers, parsed(t, "two", "nginx:latest").Containers...)

	assert.Len(t, RemoveDuplicates(list).Containers, 2)
}

func TestFiltersMatchRepositoryBehindRegistryPort(t *testing.T) {
	list := parsed(t, "one",
		"registry.local:5000/team/app:v1",
		"registry.local:5000/team/db@sha256:abc",
		"nginx:1.27",
	)

	tests := map[string]struct {
		filter func(ContainersList, []string) ContainersList
		words  []string
		want   []string
	}{
		"include path": {IncludeOnlyImages, []string{"team/app"}, []string{"registry.local:5000/team/app:v1"}},
		"include port": {IncludeOnlyImages, []string{":5000/"}, []string{"registry.local:5000/team/app:v1", "registry.local:5000/team/db@sha256:abc"}},
		"exclude path": {RemoveExcludedImages, []string{"team/"}, []string{"nginx:1.27"}},
		"tag ignored":  {IncludeOnlyImages, []string{"v1", "1.27"}, []string{}},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got := make([]string, 0, len(list.Containers))
			for _, c := range tc.filter(list, tc.words).Containers {
				got = append(got, c.FullName)
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestProcessContainerNameAcceptsSHA512(t *testing.T) {
	c, err := ProcessContainerName("nginx@sha512:abc")
	require.NoError(t, err)
	assert.Equal(t, "sha512:abc", c.Sha)
}

// Child names come from the identity, so it must match what earlier releases stored.
func TestContainerIdentity(t *testing.T) {
	for _, tc := range []struct{ ref, image, tag, sha string }{
		{ref: "nginx", image: "nginx", tag: "latest"},
		{ref: "reg:5000/app:2", image: "reg", tag: "5000/app:2"},
		{ref: "reg:5000/app", image: "reg", tag: "5000/app"},
		{ref: "reg:5000/app@sha256:ab", image: "reg", tag: "5000/app", sha: "sha256:ab"},
		{ref: "nginx@sha256:ab", image: "nginx", sha: "sha256:ab"},
	} {
		t.Run(tc.ref, func(t *testing.T) {
			c, err := ProcessContainerName(tc.ref)
			if err != nil {
				t.Fatal(err)
			}
			image, tag, sha := c.Identity()
			if image != tc.image || tag != tc.tag || sha != tc.sha {
				t.Fatalf("got %q %q %q", image, tag, sha)
			}
		})
	}
}
