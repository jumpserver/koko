package tunnel

import "github.com/jumpserver/koko/pkg/lion/guacd"

// Protected by guacdLock. Track only keys and buttons sent by this connection.
// A release already in flight when the session pauses is no longer held by
// Luna, so it cannot be recovered by the client's session_resume handler.
type desktopInput struct {
	keys    map[string]bool // present while held, true if its release was dropped
	x, y    string
	mouseUp bool
}

func (d *desktopInput) observe(i guacd.Instruction, paused bool) {
	a := i.Args
	switch i.Opcode {
	case guacd.InstructionKey:
		if len(a) != 2 || len(a[0]) > 10 {
			return
		}
		if paused {
			if _, down := d.keys[a[0]]; down && a[1] == "0" {
				d.keys[a[0]] = true
			}
		} else if a[1] == "0" {
			delete(d.keys, a[0])
		} else if a[1] == "1" && len(d.keys) < 64 {
			if d.keys == nil {
				d.keys = make(map[string]bool)
			}
			d.keys[a[0]] = false
		}
	case guacd.InstructionMouse:
		if len(a) != 3 {
			return
		}
		if paused {
			if d.x != "" && a[2] == "0" {
				d.mouseUp = true
			}
		} else if a[2] == "0" {
			d.x, d.y = "", ""
		} else if len(a[0]) <= 11 && len(a[1]) <= 11 {
			d.x, d.y = a[0], a[1]
		}
	}
}

func (d *desktopInput) resume(write func(guacd.Instruction) error) error {
	for key, released := range d.keys {
		if !released {
			continue
		}
		if err := write(guacd.NewInstruction(guacd.InstructionKey, key, "0")); err != nil {
			return err
		}
		delete(d.keys, key)
	}
	if d.mouseUp {
		// Never move the pointer to a position received during the pause.
		if err := write(guacd.NewInstruction(guacd.InstructionMouse, d.x, d.y, "0")); err != nil {
			return err
		}
		d.x, d.y, d.mouseUp = "", "", false
	}
	return nil
}

func (t *Connection) forwardInput(i guacd.Instruction, raw []byte) (bool, error) {
	t.guacdLock.Lock()
	defer t.guacdLock.Unlock()
	paused := t.lockedStatus.Load()
	if !paused {
		if _, err := t.guacdTunnel.WriteAndFlush(raw); err != nil {
			return false, err
		}
	}
	t.input.observe(i, paused)
	return !paused, nil
}

func (t *Connection) setPaused(paused bool) error {
	t.guacdLock.Lock()
	defer t.guacdLock.Unlock()
	if !paused {
		if err := t.input.resume(t.guacdTunnel.WriteInstructionAndFlush); err != nil {
			return err
		}
	}
	t.lockedStatus.Store(paused)
	return nil
}
