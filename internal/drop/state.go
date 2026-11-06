package drop

type State string

const (
	Planned   State = "planned"
	Live      State = "live"
	Disposing State = "disposing"
	Disposed  State = "disposed"
	Abandoned State = "abandoned"
	Suspended State = "suspended"
)

type Visibility string

const (
	Private Visibility = "private"
	Public  Visibility = "public"
)

type Kind string

const Static Kind = "static" // Server requires the later runtime/evidence schema.

func (s State) Valid() bool {
	switch s {
	case Planned, Live, Disposing, Disposed, Abandoned, Suspended:
		return true
	default:
		return false
	}
}

func (s State) Terminal() bool { return s == Disposed || s == Abandoned }

func CanTransition(from, to State) bool {
	switch from {
	case Planned:
		return to == Live || to == Abandoned
	case Live:
		return to == Disposing || to == Suspended
	case Suspended:
		return to == Disposing
	case Disposing:
		return to == Disposed
	default:
		return false
	}
}

func CanPublish(state State, from, to Visibility) bool {
	return state == Live && from == Private && to == Public
}

func (v Visibility) valid() bool { return v == Private || v == Public }
