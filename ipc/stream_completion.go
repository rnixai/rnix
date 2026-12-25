package ipc

import (
	"encoding/json"
	"io"
)

// streamProcessEvents writes a process's events to w until the process has
// ended. The completion has its own channel: eventCh drops events when the
// client reads slowly, and a client that never sees the completion reports a
// finished process as lost. A closed completion channel ends the stream too.
func streamProcessEvents(w io.Writer, eventCh, completion <-chan StreamEvent, stop <-chan struct{}) {
	enc := json.NewEncoder(w)
	for {
		select {
		case ev := <-eventCh:
			if enc.Encode(ev) != nil || ev.Type == StreamComplete || ev.Type == StreamError {
				return
			}
		case final, ok := <-completion:
			for {
				select {
				case ev := <-eventCh:
					if enc.Encode(ev) != nil {
						return
					}
					continue
				default:
				}
				break
			}
			if ok {
				_ = enc.Encode(final)
			}
			return
		case <-stop:
			return
		}
	}
}
