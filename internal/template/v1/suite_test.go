package v1_test

import (
	"testing"

	"github.com/Infisical/infisical/k8-operator/internal/template"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestTemplateV1(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Template V1 Suite")
}

// The operator registers the sprig functions at startup, before any template is rendered.
var _ = BeforeSuite(template.InitializeTemplateFunctions)
