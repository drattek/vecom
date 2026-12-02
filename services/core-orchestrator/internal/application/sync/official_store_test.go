package sync

import "testing"

func TestResolveOfficialStoreID(t *testing.T) {
	nissan, omniparts, chosen := nissanBrandID, omnipartsBrandID, int64(123)

	if got := resolveOfficialStoreID(&nissan, &chosen); got == nil || *got != chosen {
		t.Errorf("nissan with an explicit store = %v, want %d", got, chosen)
	}
	if got := resolveOfficialStoreID(&nissan, nil); got != nil {
		t.Errorf("nissan without a store = %d, want none", *got)
	}
	if got := resolveOfficialStoreID(&omniparts, &chosen); got == nil || *got != omnipartsOfficialStoreID {
		t.Errorf("omniparts = %v, want %d", got, omnipartsOfficialStoreID)
	}
	if got := resolveOfficialStoreID(nil, &chosen); got == nil || *got != chosen {
		t.Errorf("no brand = %v, want %d", got, chosen)
	}
}
