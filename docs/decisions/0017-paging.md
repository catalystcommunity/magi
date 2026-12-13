# 0017 A page, quiet mode, and hours for each urgency

Status: accepted

## Decision

A notice has an urgency. Magi adds a fourth one, `page`, above `high`: the
notice interrupts the person on each device until the person acknowledges
it, also when the device is in its do-not-disturb mode.

The person, not Magi, sets when a notice can interrupt:

- Quiet mode. Until its end no notice goes to a device. Quiet mode is the
  only state that stops a page.
- Hours for an urgency. Outside them a notice of that urgency waits for
  the next start. An urgency with no hours has no limit.

Code applies these settings to each notice when it is made, in the
service that keeps the notices. A notice that waits is held, not lost: it
has the time at which it goes to devices, and the person sees it in the
list of notices.

The sender selects the urgency, and code selects it for the senders that
are not a person:

- A watch of a site (a production system) has the urgency that the
  operator gave it. A site whose failure customers feel is a `page`.
- A notice of Magi about itself has the urgency of the loss: the loss
  class of the part when Magi cannot repair it ("page" or "high"), and
  "low" for a thing that happened (record 0025).
- A persona cannot send a page with `send_notice`.

A persona can set quiet mode for the person who asks ("no interruptions
until 7"). It cannot change the hours.

## Reason

The owner wants to know at once when production breaks, also in the
night and through the do-not-disturb mode of the phone. The owner does
not want a notice in the night that can wait until the morning. One
urgency for all notices cannot do the two.

Do-not-disturb of a phone is for all apps. Quiet mode is the explicit
statement of the person to Magi, so only quiet mode stops a page.

A model does not decide if a notice can wait. A wrong answer is a missed
outage or a page in the night for nothing. The operator knows which site
has customers, and the person knows their hours.

## Done when

- The conversation service has `page`, the attention settings, and the
  hold of a notice. Done: `primitives/conversation/server/quiet.go`.
- Magi looks at the sites of the installation and sends the notices.
  Done: `magi/compose/watch.go`.
- A person sets quiet mode and the hours with the command line and with a
  persona. Done: `magi quiet`, `magi attention`, the tool `quiet_mode`.
- The phone app sounds an alarm for a page through do-not-disturb, with
  the permission of the person, until the person acknowledges it. Done:
  `android/app/src/main/java/community/catalyst/magi/PageAlarm.kt`. The
  app plays the alarm and sets its volume. The first build used the sound
  of the notification, and a page on a real phone only vibrated: that
  sound depends on the alarm sound and the alarm volume of the phone.
- The web app shows a page above the conversation until the person
  acknowledges it. Done: `magi/web/src/notices.tsx` shows each open page
  in a banner at the top of the view, with "Acknowledge" as its only button.
