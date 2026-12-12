package core

// protocolError is one the client is told about: a code for the program and a
// sentence for the person. PROTOCOL.md has the list.
type protocolError struct{ code, text string }

func (e *protocolError) Error() string { return e.text }

var (
	errLogin     = &protocolError{"login", "that number and key do not belong together"}
	errElsewhere = &protocolError{"elsewhere", "this account is in use on another device"}
	errLimit     = &protocolError{"limit", "that was too often or too many, try again later"}
	errFull      = &protocolError{"full", "this server has no room for another account"}
	errNumber    = &protocolError{"number", "there is no such number"}
	errBusy      = &protocolError{"busy", "you are in a call already"}
	errNoCall    = &protocolError{"no-call", "that call is over"}
	errNoLine    = &protocolError{"no-line", "there is no outside line"}
	errInvalid   = &protocolError{"invalid", "that is not something this server understands"}
	errFailed    = &protocolError{"failed", "something went wrong on the server"}
)
