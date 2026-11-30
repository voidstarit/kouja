package state

import "testing"

func TestRecoverableTargetDrift(t *testing.T) {
	cases := []struct {
		name    string
		reasons []string
		want    bool
	}{
		{name: "none", want: false},
		{name: "target", reasons: []string{"target_absent"}, want: true},
		{name: "acl", reasons: []string{"acl_absent"}, want: true},
		{name: "target and acl", reasons: []string{"target_absent", "acl_absent"}, want: true},
		{name: "nvme target consequence", reasons: []string{"target_absent", "namespace_absent"}, want: true},
		{name: "namespace alone", reasons: []string{"namespace_absent"}, want: false},
		{name: "lv absent", reasons: []string{"lv_absent", "target_absent"}, want: false},
		{name: "size mismatch", reasons: []string{"size_mismatch"}, want: false},
		{name: "initiator mismatch", reasons: []string{"target_absent", "initiator_mismatch"}, want: false},
		{name: "unknown", reasons: []string{"future_reason"}, want: false},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if got := RecoverableTargetDrift(testCase.reasons); got != testCase.want {
				t.Fatalf("RecoverableTargetDrift(%v) = %v, want %v", testCase.reasons, got, testCase.want)
			}
		})
	}
}
