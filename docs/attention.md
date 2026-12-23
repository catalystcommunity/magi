# Attention: devices and notices

This document tells how Magi gets the attention of a person: on which
device, how, and when. The model is the computer of a starship. You talk
to it from where you are. It tells you about events when it is correct to
interrupt you, and it sends information to where you want to read it ("send
the report to my phone").

## 1. Devices

A device is a client of one person: a phone, a browser, a desktop, or a
speaker. Each client:

1. Makes a random device id one time and keeps it.
2. Says hello with `put-device` when it starts, about once a minute, and
   when its state changes. The hello gives:
   - `kind`: `phone`, `browser`, `desktop`, or `speaker`.
   - `name`: for example "Pixel 9" or "Firefox on Linux".
   - `can`: `speak` (it can play speech), `notify` (it can show system
     notifications when the client is not open), `show` (it has a screen).
   - `active`: the person uses the client now (it is in the foreground, or
     hands-free talk is on).
   - `hands_free`: the microphone stays on.
   - `health` (optional): a report of the device about itself (section
     7.1).
3. Waits for notices with `wait-notices` (a long poll of up to 25 s). The
   client connects out. Magi never connects to a device.

The conversation service keeps the devices. Only the person (or a service
with act-as) can see the devices of a person.

## 2. Notices

A notice tells the person about a persona message. The message has the
modality `notice` and is in the stream of the persona, so the conversation
keeps it. The notice has:

- `title`: a short title.
- `urgency`:
  - `low`: show it. Do not say it.
  - `normal`: say it at the next pause: when no persona speaks and the
    person does not speak.
  - `high`: say it at once. A persona that speaks stops (reason `notice`).
  - `page`: interrupt the person on each device until the person
    acknowledges the notice. A phone sounds an alarm also in its
    do-not-disturb mode. Use it only when the person must act now, for
    example when customers feel a failure. The phone app plays the alarm
    (`android/.../PageAlarm.kt`): its own sound, on the alarm volume of
    the phone. The app sets the alarm volume to 70 % of the highest when
    it is lower, and gives the old volume back when the alarm stops. The
    silent mode and the vibrate mode do not stop the alarm. The alarm
    stops when the person acknowledges the page, and after 10 minutes;
    the notification stays. A phone that the person set to stop alarms
    too (the do-not-disturb mode with no alarms) makes no sound.
    The web app shows a page in a banner above the views until the person
    acknowledges it (`magi/web/src/notices.tsx`). The banner has no other
    way to close it.
- `device`: the device that the notice is for. Without it, all devices of
  the person get the notice.

A notice that is said (`normal` or `high`) gets its audio in parts, as a
spoken reply. Thus a client can start to say it in less than one second.

### 2.1 What a client does with a notice

| Condition | Action | `how` |
| --- | --- | --- |
| The client can play audio, the person uses it, and urgency is not `low` | Chime, then say the notice | `spoken` |
| The client is not in use and it can show system notifications | System notification | `notified` |
| All other conditions | Show it in the notice tray | `shown` |

The client records the delivery with `deliver-notice`. A notice goes to a
device one time only. The notice stays open until the person acknowledges
it (`ack-notice`) on one device. A notice that a client said to the end
while the person used it is acknowledged. When a notice closes, the other
devices get its id in `closed` of `wait-notices` and remove it.

Notices that nobody acknowledges go to devices for 24 hours.

### 2.2 Attention settings: quiet mode and hours

Each person has attention settings (`get-attention`, `put-attention`).
They decide when a notice goes to a device. Code applies them; no model
does.

- Quiet mode (`quiet_until_ms`): until that time no notice goes to a
  device, a page included. Quiet mode is the only state that stops a
  page. It lasts 31 days at most.
- Hours (`hours`): for an urgency, the hours of the day in which its
  notices go to devices, as local times in `zone`. Outside the hours a
  notice waits for the next start. An urgency with no entry has no
  limit. With hours for `normal` and `high` and none for `page`, a task
  that is ready for review waits for the morning, and a page comes at
  3 AM.

A notice that the settings hold has `deliver_after_ms`. `wait-notices`
does not give it to a device before that time, and `list-notices` shows
it. Its 24 hours start at that time. A change of the settings releases or
holds the notices that no device got.

A person sets them in three ways:

- `magi quiet 2h`, `magi quiet until 07:00`, `magi quiet off`.
- `magi attention zone America/Denver`, and
  `magi attention hours normal 07:00-22:00` (`off` removes the hours).
- The persona tool `quiet_mode` ("no interruptions for two hours", "quiet
  until 7 tomorrow", "end quiet mode"). A persona cannot change the
  hours.

## 3. Who sends notices

- A persona, with the tool `send_notice`, when the person asks for it ("send
  it to my phone", "tell me when it is done") or when a long answer is
  better to read than to hear. The persona names the device with a word
  ("phone", "laptop", a device name, or "all"). The tool `list_devices`
  shows the devices and which are in use.
- Tasks. Each event of a code-change task is a notice from the persona that
  started the task:

  | Event | Urgency |
  | --- | --- |
  | Ready for review | normal |
  | Checks failed and the task stopped, merge failed, push failed, release failed | normal |
  | Merged, rejected, released, done, stopped by the person | low |

- Magi itself, about its own health, in the system feed (section 3.2).

### 3.1 Watches

Magi looks at the sites that the installation names in the file of
`MAGI_WATCHES` (a JSON array; in the cluster, the ConfigMap `magi-watches`
with `WATCHES=true`):

```json
[{"name": "Shop production", "url": "https://shop.example.local/health",
  "contains": "ok", "every_s": 60, "failures": 3, "urgency": "page",
  "owners": ["user:a@example.local"]}]
```

- Each `every_s` seconds (default 60) Magi sends a GET request. An answer
  with a status from 200 to 299, and with the text of `contains` when it
  is set, is healthy.
- After `failures` looks in a row that fail (default 3), the site is
  down: each owner gets the notice "Down: NAME" with the cause, with the
  `urgency` of the watch (default `page`). The owners are the admins when
  the watch names none.
- Give `page` to a site whose failure customers feel, and `high` or
  `normal` to a site that can wait. The attention settings of each owner
  then decide the time.
- At the first healthy look after that, each owner gets "Recovered: NAME"
  (`normal`).
- The state is in memory. After a start of Magi, a site that is still
  down gives its notice one more time.
- The sites are systems of the person. Their notices stay in the
  conversation of `persona:engineering`.

### 3.2 The system feed

Magi tells about its own health in the system feed
(`docs/decisions/0025-system-feed.md`). The feed is one stream for each
person, with the reserved subject `system:magi` in the place of the
persona. The author of each entry is the Magi system (author kind
`system`, author `magi`).

- The feed is not the conversation of a persona. No persona answers in
  it, and the person does not write in it: `say` refuses it, and the
  conversation service accepts only posts of the system in it.
- These notices go to the feed: the incidents of the release watch, the
  incidents of the placement, the outages of the call watch, and the
  notices of an app update (section 7).
- The notices of the feed go to the devices with their urgency and the
  attention settings of the person, as other notices do.
- The urgency follows the risk of no action now. The loss class of the
  part (`lossClasses` in `magi/compose/loss.go`) gives the urgency of a
  loss that Magi cannot repair: `page` or `high`. Today each part is
  `high`. A thing that happened and needs no action (a repair that
  worked, a restart, a failover, a recovery, a later model of a route, an
  app update) has urgency `low`.
- `read` with persona `system:magi` reads the feed. `list-notices` with
  persona `system:magi` gives only the notices of the feed, the newest
  first.
- The web client shows the feed as the entry "Magi system" below the
  personas. The entry is read-only: it has no input box. It shows the
  notices, the newest first, each with its urgency.
- The Android app shows the feed as the entry "Magi system" after the
  personas. The entry is read-only: it has no input box, no microphone,
  and no wake name. It shows the notices, the newest first, each with its
  urgency. A tap on a notification of the feed opens the feed.

## 4. The engineering manager

The persona `persona:engineering` ("Engineering manager") runs the coding
tasks of the person. It starts tasks with complete instructions, follows
many tasks at the same time, gives the status in a few sentences, reads
the change of a task that waits for review, and gives a short summary.

Questions about the code: when the person asks how the software works,
why it did something, or where something is, and the other tools do not
answer it, the persona starts an investigation (`investigate`). A request
for a change is not a question: the persona starts the code change at
once, and the apprentice of that change reads the code. An
apprentice reads and runs the code in an environment on a runner and
changes nothing. The persona says only that it looks into it. Some
minutes later Magi gives the persona the answer with an event, and the
persona tells the person: the conclusion, the files and lines that
support it, and the link to a page with the full answer
(`magi/README.md`, "Investigation workflow"). The persona starts an
investigation with no confirmation: it changes nothing, it gets no
secret, and code limits the number.

Decisions:

- `revise` sends the task back to the apprentice with a comment. The
  persona can do this when the person asks for changes.
- `approve` (merge and release), `reject`, and `merge` (an open pull
  request) are decisions of the person.
- The person tells the decision: no confirmation. Magi does the decision
  when the message of the person names it ("Merge it", "Approve the flag
  change") and the task is clear. The task is clear when it is the only
  task of the person that waits for that decision, or when the message has
  its id or two words of its title. A question ("Did that get merged?"), a
  condition ("Merge it after the tests pass"), and a refusal ("Do not merge
  it yet") are not instructions (`tells` in `magi/compose/personas.go`).
  The code reads the message of the person, thus text of a task that the
  turn read cannot make or change this decision.
- The persona proposes the decision: one agreement. Magi checks three
  conditions before it does the decision:
  1. The call has `confirm` true.
  2. An earlier turn of the persona (in the last 30 minutes, in one of the
     last four messages of the person) asked to confirm the same outcome
     for the same task. Magi reads this from the record of that turn, which
     only the Magi service writes. Or the persona reply just before the
     message of the person names the outcome and the task (its id or
     title): the persona asked in its own words. Thus the person had a
     message in which to say yes or no.
  3. The current turn did not read task output (`task_status`,
     `task_diff`) before the decision. Task output can contain
     instructions from an attacker (`docs/prompt-injection.md`).

Claims: a model can say that it did something that it did not do. When a
reply says that the persona started a task, sent a notice, decided or
stopped a task, or recorded something, and the tool for it did not succeed
in the same turn, Magi tells the model so one time: call the tool, or write
the reply again without the claim (`falseClaim` in
`magi/compose/personas.go`).

A reply that repeats the person is not a claim. When the person writes
"PR is merged" and the persona answers "Got it. The PR is merged.", Magi
adds no check note (`personSaid`).

When the person says that a pull request is merged, the decision `merged`
makes Magi read its state on GitHub at once. It needs no agreement.

Facts of the installation: a small model can answer a question about
the devices of the person, the health of the installation, the models, or
the runners with facts that it made up. When the message of the person
asks about one of these and no tool for it gave a result in the turn, Magi
tells the model so one time: look it up and answer from the result
(`unread` in `magi/compose/lookup.go`). The same rule applies to a
question for all records of a kind ("list every person that you have a
record of"): the context of a turn has only the records that the words
of the message found, and the query gives the whole list. When the model still does not look
it up, the reply gets the note "this answer is not from a look-up".

Promises: a turn ends with its reply. When a reply ends with something
that the persona will do now ("I'll merge it now"), Magi tells the model
so one time: do it with a tool, or ask the person (`emptyPromise`). A
turn that started an investigation is the exception: "I'll look into it"
is then true, because the answer comes with an event (`investigating`).

A decision that the model does not record: the message of the person
tells a decision, or it only agrees ("Yes", "Go ahead") with a request of
the turn before. When the model does not call `decide_task` in that turn,
Magi makes the call (`toldRun`, `agreedDecision`). The same conditions
apply. The reply is then a fixed sentence of Magi.

### 4.1 Read tools of each persona

A persona does not answer from the conversation alone. Each persona has
these tools, which change nothing (`readTools` in
`magi/compose/personas.go`):

| Tool | Gives |
| --- | --- |
| `recall` | The records of the person that the words of a question find |
| `query_knowledge` | The records of the person by type and filter: all things of one kind, all facts with one relation or about one thing, the events of a period (`docs/knowledge.md`, "Queries") |
| `search_conversation` | Earlier messages |
| `web_search`, `read_page` | The web |
| `magi_system` | The installation: health, incidents, releases and versions, runners, models, devices |
| `list_models`, `list_runners`, `list_devices` | The models, the runner machines, and the devices of the person |
| `list_tasks`, `task_status` | The tasks of the person and the state of one task |

`magi_system` has a topic. A person who is not an admin (`MAGI_ADMINS`)
gets a summary of each topic: the number of parts that are not ready and
their names, the number of incidents, the last release. An admin also
gets each part, each incident with its message, and each release with
its reason. The topic `diagnose` gives the pods, the cluster events, and
the last log lines of one part. It is for an admin only. A log is the
output of a program, thus a turn that read it cannot approve, reject, or
merge a task.

The tools that act on tasks (`start_code_change`, `investigate`,
`decide_task`, `task_diff`, `terminal_link`) stay with the engineering
manager, and `start_code_change` also with the default persona. The
executive assistant says that the engineering manager does software work.

## 5. Call a persona by name

A message that starts with the name of a persona and a comma, colon, or
exclamation mark goes to that persona, from any conversation: "Computer,
what time is it?" goes to Magi, "Engineering, what is the status?" goes to
the engineering manager. Magi and "computer" call `persona:magi`;
"engineering" and "engineering manager" call `persona:engineering`; the
name of any persona calls that persona. The reply of `say` has the
persona, and the clients then show that conversation. "computer science is
hard" calls nobody, because no comma follows the name.

A greeting can come before the name: "Hey, Archimedes, what is running?"
("hey", "hi", "hello", "ok", "okay", with or without a mark after it). A
proper name of a persona ("Beatrice", "Archimedes") needs no mark after
it.

Speech to text does not always write a proper name the same way. For a
spoken message, a first word that is almost the proper name also calls the
persona: one different letter for a name of 5 letters, two for a name of
8 letters or more. A message that a person wrote must have the name. When
a spoken message has a greeting and then a word that is no name, the log
of Magi has that one word (`spoken name not known`). Add such a word to
the household lexicon as a form that speech to text hears.

### 5.1 Wake word

In hands-free talk, the microphone hears all talk in the room. With the
option "Wake word", the client sends each turn with `wake_word` true. Magi
then takes only a turn that starts with the name of a persona ("Computer,
...", "Engineering, ..."). For other turns, Magi keeps nothing: it does not
store the audio or the text, and the response has `ignored` true.

The name opens a conversation. After Magi takes a turn with a name, the
client sends the next turns without `wake_word`, so the person talks with
no name. Magi ends the conversation: a spoken message that is only "Thank
you", "End of conversation", "Goodbye", or "End of line" gives `ended`
true. Magi keeps no audio of it, and writes one line in the conversation
("Conversation ended", with the words that ended it), so that the person
sees the end. The client then sends `wake_word` again. The end of a conversation is a decision. A decision model will
replace the list of phrases. The client also ends a conversation that
had no turn and no reply for 5 minutes.

While a persona speaks, only speech that starts with a name stops it
(`check-overlap` with `wake_word`). A turn that the microphone heard while
a reply played is the voice of the persona from the loudspeaker: the
client does not send it.

The voice says "the link" for a web link in a reply, not its letters
(`spokenText` in `magi/compose/speech.go`). The clients show the link.

A loudspeaker next to a microphone sends the voice of the persona back.
Magi does not take a spoken message that repeats the words of a spoken
reply of the last 90 seconds, with or without the wake word (`echo` in
`magi/compose/conversation.go`).

A device with a voice print of its person (`docs/speech-interaction.md`,
section 3.2) sends its check with a spoken turn (`speaker` in `say`). The
device does not send a turn that it rejected. For a turn that the device
was not sure about, Magi checks the audio again with the voice profile of
the person. When that check fails, Magi keeps nothing of the turn, as for
a turn with no name. Code decides this with a fixed limit.

The Android app listens for the names at all times when the option is on
(the default): from its start, with the app closed, and after the phone
starts. The person does not touch the microphone button for it. The option
off stops the microphone. The microphone button is live talk: a
conversation with no name, until a second tap or the end of the
conversation.

## 6. The voice of a persona

A persona has one voice for all people. An operator sets it with
`put-persona` (`voice`, an id of `list-voices`). A spoken reply and a
spoken notice of the persona use it. A `say` call with `voice` uses that
voice for its reply. A persona with no voice uses the default voice of
the speech engine.

## 7. The version of a client app

A client app tells its version with `put-device` (`app_version`,
`app_build`) and why its last update did not install (`update_error`).

- `put-app-release` sends a notice to each phone that told an older
  build, in the system feed of its person, with urgency low. The answer of `wait-notices` has the newest build
  (`app_build`), so the app downloads the build when the notice comes.
  The app installs it only when the person says so.
- A release can name the task that made it (`task`). When a device of the
  owner of that task tells the new build, or a new `update_error`, Magi
  starts a turn of the persona of the task (an event,
  `docs/decisions/0009-events-wake-personas.md`). The persona then tells
  the person that the phone runs the build, or what went wrong.
- A task that changes the app makes the release itself: the merge step
  of a runner with the Android toolchains builds the app (`app` in the
  runner configuration, `magi/README.md`), and the rollout step makes the
  build the release, with the task as its source. An operator can also
  make a release (`magi app-release CODE NAME APK TASK`).

### 7.1 The health of a device

A device can report about itself with each `put-device` (`health`):

| Field | Meaning |
| --- | --- |
| `battery` | The charge in percent |
| `charging` | The device charges now |
| `window_s` | The seconds that the counters below are for (the time since the report before) |
| `listen_s` | The microphone of hands-free talk was on |
| `sound_s` | The sound gate was open, so the models of the device ran |
| `wakes` | Wake names that the device heard from the person |
| `turns` | Spoken turns that the device sent |
| `dropped` | Turns that the voice print rejected |
| `alarm_volume` | The volume of the alarm stream (0 to `alarm_max`) |
| `alarm_max` | The highest volume of the alarm stream |
| `ringer` | The ringer mode: `silent`, `vibrate`, or `normal` |
| `dnd` | The interruption filter: `off`, `priority`, `none`, or `alarms` |
| `dnd_access` | The app has permission to change the interruption filter |
| `notify` | The app can show notifications |
| `mic_wanted` | The wake word is on in the settings of the app (the default), or live talk is on |
| `mic_on` | The microphone listens now |
| `mic_problem` | Why the microphone is off though `mic_wanted` is true (at most 200 characters; "" when there is no problem) |
| `models` | The voice models: `ok`, `absent` (the build has none), or `failed` (they did not load) |
| `wake_names` | The count of names that the spotter of the device has |

- Magi sends one notice of urgency `high` when a phone reports that it
  cannot sound (the `notify` field is false, or the `dnd` field is
  `none`). The notice comes once per device per bad state, and again
  after the phone reported a good state between. A low alarm volume is
  not such a state. A report with no sound fields does not change the
  state. Magi copies the sound fields of the report before into such a
  report.

- The conversation service keeps the last report on the device and each
  report for 14 days (`list-device-reports`). Only the person, or a
  service that acts for the person, reads them.
- Code computes the battery use from the reports of the last 24 hours
  (`magi/compose/devicehealth.go`): the fall of the battery in percent for
  each hour while the device did not charge, for the time with the
  microphone on and for the time with it off. It counts the time between
  two reports only when they are 5 minutes or less apart, the device did
  not charge, and the battery did not go up. It gives a rate only from 2
  hours of such time or more.
- The tool `list_devices` of a persona shows the battery, the two rates,
  the counters of hands-free talk, and the state of hands-free talk from
  the last report (the microphone fields above). `magi devices` shows
  that state too. No model reads the reports.
- The conversation service cuts `mic_problem` to 200 characters. It
  refuses a `models` value that is not in the list.
- The reports stay in the installation. They do not go to a model
  provider outside it.

## 8. Status

Done: devices and notices in the conversation service and the Magi API,
the tools `send_notice` and `list_devices`, task notices, the engineering
manager, and the web client (hello, notice loop, chime, tray, system
notifications), the Android client (system notifications from a
foreground service, notices said after a tone while the app is open), and
calling a persona by name, with an optional wake word. While hands-free talk is on, the Android
notice service also has the foreground type `microphone`, so the
microphone works with the screen off. Also done in Magi: the voice profile of a person, the check of a spoken turn that a device was not sure about, and the health reports of a device (section 7.1). Not done: a wake word on the device (today the server decides after STT, so the audio of each turn goes to Magi and Magi drops it), and the voice print in the clients.
