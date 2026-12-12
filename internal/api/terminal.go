package api

// TermMsg is a client message of a terminal WebSocket, sent as JSON text.
type TermMsg struct {
	T    string `json:"t"` // "i" input, "r" resize
	D    string `json:"d,omitempty"`
	Cols uint16 `json:"c,omitempty"`
	Rows uint16 `json:"r,omitempty"`
}

// TermStatus is a server message of a terminal WebSocket, sent as JSON
// text: "run" follows the scrollback and names the run the stream is
// bound to ("" for none); "ended" says why the stream ends, before the
// daemon closes it.
type TermStatus struct {
	T string `json:"t"`
	D string `json:"d"`
}
