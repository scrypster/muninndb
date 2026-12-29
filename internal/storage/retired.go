package storage

type RetiredView struct{ ids map[[16]byte]struct{} }

func (v RetiredView) Contains(id [16]byte) bool { _, ok := v.ids[id]; return ok }
func (v RetiredView) Len() int                  { return len(v.ids) }
func NewRetiredView(ids [][16]byte) RetiredView {
	set := make(map[[16]byte]struct{}, len(ids))
	for _, id := range ids {
		set[id] = struct{}{}
	}
	return RetiredView{ids: set}
}
