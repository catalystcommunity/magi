package main

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	magiapi "github.com/catalystcommunity/magi/magi/api"
)

// Devices and notices (docs/attention.md). "watch" makes this program a
// desktop device of the person: it prints the notices, and with -play it
// says them.

const attentionUsage = `
  devices                    list your devices that use Magi
  notices [-open]            list your notices, newest first
  ack ID                     acknowledge a notice (it closes on all devices)
  watch [-name N] [-play]    be a desktop device: print notices as they
                             come; -play says them (aplay, paplay, or afplay)
  quiet [2h | until 07:00 | off]
                             quiet mode: no notice interrupts you, a page
                             included, until the time; no argument shows it
  attention                  show your attention settings
  attention zone ZONE        the time zone of the hours (America/Denver)
  attention hours URGENCY 07:00-22:00 | off
                             notices of the urgency (low, normal, high, page)
                             go to your devices only in these hours`

func (c *cli) attention(cmd string, args []string) (bool, error) {
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	switch cmd {
	case "devices":
		res, err := c.magi.ListDevices(c.ctx, magiapi.ListDevicesRequest{})
		if err != nil {
			return true, err
		}
		for _, d := range res.Devices {
			state := ""
			if d.Active {
				state = " in use"
			}
			if d.HandsFree {
				state += " hands-free"
			}
			fmt.Printf("%s  %-8s %-24s seen %s%s\n", d.Id, d.Kind, d.Name, time.UnixMilli(int64(d.SeenMs)).Format("Jan 2 15:04"), state)
			if line := soundLine(d.Health); line != "" {
				fmt.Printf("    sound: %s\n", line)
			}
			if line := micLine(d.Health); line != "" {
				fmt.Printf("    microphone: %s\n", line)
			}
		}
		return true, nil
	case "notices":
		open := fs.Bool("open", false, "only notices that are not acknowledged")
		fs.Parse(args)
		res, err := c.magi.ListNotices(c.ctx, magiapi.ListNoticesRequest{Open: open, Limit: ptr(uint64(30))})
		if err != nil {
			return true, err
		}
		for _, n := range res.Notices {
			printNotice(n)
		}
		return true, nil
	case "ack":
		if len(args) != 1 {
			return true, errors.New("ack ID")
		}
		_, err := c.magi.AckNotice(c.ctx, magiapi.AckNoticeRequest{Id: args[0]})
		return true, err
	case "quiet":
		if len(args) == 0 {
			return true, c.showAttention()
		}
		until, err := quietUntil(args, time.Now())
		if err != nil {
			return true, err
		}
		ms := uint64(0)
		if !until.IsZero() {
			ms = uint64(until.UnixMilli())
		}
		if _, err := c.magi.PutAttention(c.ctx, magiapi.PutAttentionRequest{QuietUntilMs: &ms}); err != nil {
			return true, err
		}
		return true, c.showAttention()
	case "attention":
		switch {
		case len(args) == 0:
			return true, c.showAttention()
		case len(args) == 2 && args[0] == "zone":
			if _, err := c.magi.PutAttention(c.ctx, magiapi.PutAttentionRequest{Zone: &args[1]}); err != nil {
				return true, err
			}
			return true, c.showAttention()
		case len(args) == 3 && args[0] == "hours":
			a, err := c.magi.GetAttention(c.ctx, magiapi.GetAttentionRequest{})
			if err != nil {
				return true, err
			}
			hours, err := setHours(a.Hours, args[1], args[2])
			if err != nil {
				return true, err
			}
			if _, err := c.magi.PutAttention(c.ctx, magiapi.PutAttentionRequest{Hours: hours}); err != nil {
				return true, err
			}
			return true, c.showAttention()
		}
		return true, errors.New("attention | attention zone ZONE | attention hours URGENCY HH:MM-HH:MM|off")
	case "watch":
		host, _ := os.Hostname()
		name := fs.String("name", "magi on "+host, "device name")
		play := fs.Bool("play", false, "say notices")
		fs.Parse(args)
		return true, c.watch(*name, *play)
	}
	return false, nil
}

// quietUntil gives the end of quiet mode for the arguments of "quiet": a
// duration ("2h", "45m"), "until HH:MM" (the next time that the clock of
// this machine shows it), or "off" (the zero time).
func quietUntil(args []string, now time.Time) (time.Time, error) {
	usage := errors.New("quiet 2h | quiet until 07:00 | quiet off")
	switch {
	case len(args) == 1 && args[0] == "off":
		return time.Time{}, nil
	case len(args) == 1:
		d, err := time.ParseDuration(args[0])
		if err != nil || d <= 0 {
			return time.Time{}, usage
		}
		return now.Add(d), nil
	case len(args) == 2 && args[0] == "until":
		t, err := time.Parse("15:04", args[1])
		if err != nil {
			return time.Time{}, usage
		}
		at := time.Date(now.Year(), now.Month(), now.Day(), t.Hour(), t.Minute(), 0, 0, now.Location())
		if !at.After(now) {
			at = at.AddDate(0, 0, 1)
		}
		return at, nil
	}
	return time.Time{}, usage
}

// setHours gives the hours with the entry of urgency set to spec
// ("HH:MM-HH:MM"), or with no entry for it ("off"). The server checks the
// urgency and the times.
func setHours(hours []magiapi.AttentionHours, urgency, spec string) ([]magiapi.AttentionHours, error) {
	out := []magiapi.AttentionHours{}
	for _, h := range hours {
		if h.Urgency != urgency {
			out = append(out, h)
		}
	}
	if spec == "off" {
		return out, nil
	}
	start, end, ok := strings.Cut(spec, "-")
	if !ok {
		return nil, errors.New("give the hours as HH:MM-HH:MM, or off")
	}
	return append(out, magiapi.AttentionHours{Urgency: urgency, Start: start, End: end}), nil
}

// soundLine builds the sound state line for a device health report.
// Each alarm field is optional on its own.
// It returns "" when the health is nil or has no sound fields.
func soundLine(h *magiapi.DeviceHealth) string {
	if h == nil {
		return ""
	}
	var parts []string
	if h.AlarmVolume != nil && h.AlarmMax != nil {
		parts = append(parts, fmt.Sprintf("alarm %d/%d", *h.AlarmVolume, *h.AlarmMax))
	} else if h.AlarmVolume != nil {
		parts = append(parts, fmt.Sprintf("alarm %d", *h.AlarmVolume))
	} else if h.AlarmMax != nil {
		parts = append(parts, fmt.Sprintf("alarm max %d", *h.AlarmMax))
	}
	if h.Ringer != nil {
		parts = append(parts, "ringer "+*h.Ringer)
	}
	if h.Dnd != nil {
		parts = append(parts, "dnd "+*h.Dnd)
	}
	if h.DndAccess != nil {
		if *h.DndAccess {
			parts = append(parts, "dnd access yes")
		} else {
			parts = append(parts, "dnd access no")
		}
	}
	if h.Notify != nil {
		if *h.Notify {
			parts = append(parts, "notifications on")
		} else {
			parts = append(parts, "notifications off")
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, ", ")
}

// micLine builds the line of hands-free talk for a device health report:
// the choice of the person, the microphone, why it is off, the voice
// models, and the wake names. It returns "" when the health has none of
// them.
func micLine(h *magiapi.DeviceHealth) string {
	if h == nil {
		return ""
	}
	var parts []string
	if h.MicWanted != nil {
		if *h.MicWanted {
			parts = append(parts, "wanted on")
		} else {
			parts = append(parts, "turned off")
		}
	}
	if h.MicOn != nil {
		if *h.MicOn {
			parts = append(parts, "listening")
		} else {
			parts = append(parts, "off")
		}
	}
	if p := deref(h.MicProblem); p != "" {
		parts = append(parts, fmt.Sprintf("why: %q", p))
	}
	if h.Models != nil {
		parts = append(parts, "models "+*h.Models)
	}
	if h.WakeNames != nil {
		parts = append(parts, fmt.Sprintf("%d wake names", *h.WakeNames))
	}
	return strings.Join(parts, ", ")
}

func (c *cli) showAttention() error {
	a, err := c.magi.GetAttention(c.ctx, magiapi.GetAttentionRequest{})
	if err != nil {
		return err
	}
	if q := time.UnixMilli(int64(deref(a.QuietUntilMs))); q.After(time.Now()) {
		fmt.Printf("quiet mode until %s: no notice interrupts you, a page included\n", q.Format("Mon Jan 2 15:04"))
	} else {
		fmt.Println("quiet mode is off")
	}
	fmt.Printf("zone %s\n", a.Zone)
	if len(a.Hours) == 0 {
		fmt.Println("no hours: each notice goes to your devices at once")
	}
	for _, h := range a.Hours {
		fmt.Printf("%-6s goes to your devices from %s to %s; outside these hours it waits\n", h.Urgency, h.Start, h.End)
	}
	return nil
}

func printNotice(n magiapi.Notice) {
	state := "open"
	if n.AckedMs != nil {
		state = "done"
	} else if at := time.UnixMilli(int64(deref(n.DeliverAfterMs))); at.After(time.Now()) {
		state = "held until " + at.Format("Jan 2 15:04")
	}
	fmt.Printf("%s  %s  %s  [%s, %s]\n  %s\n", n.Id, time.UnixMilli(int64(n.CreatedMs)).Format("Jan 2 15:04"), n.Title, n.Urgency, state,
		strings.ReplaceAll(strings.TrimSpace(n.Text), "\n", "\n  "))
}

// deviceID is the id of this program as a device, kept in the config
// directory.
func deviceID() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	p := filepath.Join(dir, "magi", "device-id")
	if b, err := os.ReadFile(p); err == nil && len(strings.TrimSpace(string(b))) >= 8 {
		return strings.TrimSpace(string(b)), nil
	}
	b := make([]byte, 12)
	rand.Read(b)
	id := "cli-" + hex.EncodeToString(b)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return "", err
	}
	return id, os.WriteFile(p, []byte(id+"\n"), 0o600)
}

func player() []string {
	if runtime.GOOS == "darwin" {
		return []string{"afplay"}
	}
	for _, p := range [][]string{{"paplay"}, {"aplay", "-q"}} {
		if _, err := exec.LookPath(p[0]); err == nil {
			return p
		}
	}
	return nil
}

func (c *cli) watch(name string, play bool) error {
	id, err := deviceID()
	if err != nil {
		return err
	}
	var cmd []string
	can := []string{"show"}
	if play {
		if cmd = player(); cmd == nil {
			return errors.New("-play needs aplay, paplay, or afplay")
		}
		can = append(can, "speak")
	}
	hello := func() error {
		_, err := c.magi.PutDevice(c.ctx, magiapi.PutDeviceRequest{Id: id, Kind: "desktop", Name: name, Can: can, Active: ptr(true)})
		return err
	}
	if err := hello(); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "watching as %s (%s)\n", name, id)
	last, closed := time.Now(), uint64(0)
	for {
		if time.Since(last) > time.Minute {
			hello()
			last = time.Now()
		}
		r, err := c.magi.WaitNotices(c.ctx, magiapi.WaitNoticesRequest{Device: id, WaitMs: ptr(uint64(25000)), ClosedAfter: &closed})
		if err != nil {
			fmt.Fprintln(os.Stderr, "magi:", err)
			time.Sleep(5 * time.Second)
			hello()
			continue
		}
		closed = r.NowMs
		for _, cid := range r.Closed {
			fmt.Printf("(closed %s)\n", cid)
		}
		for _, n := range r.Notices {
			fmt.Print("\a")
			printNotice(n)
			how := "shown"
			if play && n.Urgency != "low" && c.playMessage(cmd, n.Message) == nil {
				how = "spoken"
			}
			c.magi.DeliverNotice(c.ctx, magiapi.DeliverNoticeRequest{Id: n.Id, Device: id, How: how})
		}
	}
}

// playMessage says the parts of a message as they come.
func (c *cli) playMessage(cmd []string, message string) error {
	after := uint64(0)
	for {
		r, err := c.magi.Listen(c.ctx, magiapi.ListenRequest{Message: message, After: &after, WaitMs: ptr(uint64(20000))})
		if err != nil {
			return err
		}
		for _, p := range r.Parts {
			a, err := c.magi.GetAudio(c.ctx, magiapi.GetAudioRequest{Digest: p.Audio})
			if err != nil {
				return err
			}
			f, err := os.CreateTemp("", "magi-*.wav")
			if err != nil {
				return err
			}
			f.Write(a.Body)
			f.Close()
			err = exec.Command(cmd[0], append(cmd[1:], f.Name())...).Run()
			os.Remove(f.Name())
			if err != nil {
				return err
			}
		}
		after += uint64(len(r.Parts))
		if r.Done {
			if after == 0 {
				return errors.New("no audio")
			}
			return nil
		}
	}
}

// personaID accepts a short persona name: "engineering" is
// "persona:engineering".
func personaID(p string) string {
	if p != "" && !strings.Contains(p, ":") {
		return "persona:" + p
	}
	return p
}
