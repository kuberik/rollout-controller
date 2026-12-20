package controller

import (
	"strings"
	"testing"
	"time"

	. "github.com/onsi/gomega"
)

func TestCooldownGateNameFitsAndIsStable(t *testing.T) {
	g := NewWithT(t)
	long := strings.Repeat("a", 60)
	for _, kind := range []string{cooldownPolicyKind, clusterCooldownPolicyKind} {
		n := cooldownGateName(kind, "ns", long, long)
		g.Expect(len(n)).To(BeNumerically("<=", 63))
		g.Expect(n).To(Equal(cooldownGateName(kind, "ns", long, long)))
		g.Expect(n).To(MatchRegexp(`-[0-9a-f]{5}$`))
	}
	g.Expect(cooldownGateName(cooldownPolicyKind, "ns", "p", "r")).
		NotTo(Equal(cooldownGateName(clusterCooldownPolicyKind, "ns", "p", "r")))
	g.Expect(cooldownGateName(clusterCooldownPolicyKind, "", "p", "r")).To(HavePrefix("cluster-cooldown-p-r-"))
}

func TestCooldownHumanDurations(t *testing.T) {
	g := NewWithT(t)
	g.Expect(humanAge(30 * time.Hour)).To(Equal("1 day"))
	g.Expect(humanAge(19 * time.Hour)).To(Equal("19 hours"))
	g.Expect(humanAge(5 * time.Second)).To(Equal("less than a minute"))
	g.Expect(humanMinAge(168 * time.Hour)).To(Equal("7 days"))
	g.Expect(humanMinAge(36 * time.Hour)).To(Equal("36 hours"))
	g.Expect(humanMinAge(90 * time.Second)).To(Equal("1m30s"))
	g.Expect(hyphenatedMinAge(168 * time.Hour)).To(Equal("7-day"))
	g.Expect(hyphenatedMinAge(36 * time.Hour)).To(Equal("36-hour"))
	g.Expect(hyphenatedMinAge(90 * time.Second)).To(Equal("1m30s"))
}
