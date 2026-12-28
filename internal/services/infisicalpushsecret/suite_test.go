package infisicalpushsecret_test

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestInfisicalPushSecret(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "InfisicalPushSecret Suite")
}
