package kubernetes_test

import (
	"testing"

	"github.com/l3montree-dev/devguard-k8s-image-inventory/kubernetes"
	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type labelLookup struct {
	labels map[string]map[string]string
	err    error
	calls  int
}

func (l *labelLookup) get(name string) (map[string]string, error) {
	l.calls++
	if l.err != nil {
		return nil, l.err
	}
	return l.labels[name], nil
}

func TestNamespaceFilterEmptySelectorSelectsEverything(t *testing.T) {
	lookup := &labelLookup{}
	f, err := kubernetes.NewNamespaceFilter("", nil, lookup.get, 0)
	assert.NoError(t, err)
	assert.True(t, f.Selected("anything"))
	assert.Equal(t, 0, lookup.calls)
}

func TestNamespaceFilterMatchesLabelSelector(t *testing.T) {
	lookup := &labelLookup{labels: map[string]map[string]string{
		"opendesk": {"devguard": "enabled"},
		"other":    {"devguard": "disabled"},
		"bare":     nil,
	}}
	f, err := kubernetes.NewNamespaceFilter("devguard=enabled", nil, lookup.get, 0)
	assert.NoError(t, err)

	assert.True(t, f.Selected("opendesk"))
	assert.False(t, f.Selected("other"))
	assert.False(t, f.Selected("bare"))
}

func TestNamespaceFilterIgnoresNamespaces(t *testing.T) {
	lookup := &labelLookup{labels: map[string]map[string]string{
		"opendesk": {"devguard": "enabled"},
		"ignored":  {"devguard": "enabled"},
	}}

	for _, selector := range []string{"", "devguard=enabled"} {
		f, err := kubernetes.NewNamespaceFilter(selector, []string{"kube-system", " ignored"}, lookup.get, 0)
		assert.NoError(t, err)

		assert.True(t, f.Selected("opendesk"))
		assert.False(t, f.Selected("ignored"))
		assert.False(t, f.Selected("kube-system"))
	}
}

func TestWithoutIgnoredNamespaces(t *testing.T) {
	ns := func(name string) corev1.Namespace {
		return corev1.Namespace{ObjectMeta: meta.ObjectMeta{Name: name}}
	}

	result := kubernetes.WithoutIgnoredNamespaces(
		[]corev1.Namespace{ns("a"), ns("kube-system"), ns("b")},
		[]string{"kube-system"},
	)

	assert.Equal(t, []corev1.Namespace{ns("a"), ns("b")}, result)
}
