# 0101. The transcribe port says where speech was heard and has no text

Status: accepted, 2026-12-30 (the owner's decision). It adds to the transcribe port of [0074](0074-voice-is-a-port-of-its-own.md).

## Context

A speech engine can hear speech and give no text for it, and a server can say at which times this happened (`"unread"` in `verbose_json`). The port had no place for it, so the driver dropped it and lost speech stayed silent. A host must also tell "the engine reports that nothing was lost" from "this engine does not report it".

## Decision

1. **`Extent.unread` is a message**, `UnreadSpeech`, with a list of `TimeSpan`. Unset: not reported. Set and empty: the engine knows of no lost speech. An added field of `atoom.transcribe.v1alpha1`: old hosts and drivers go on as before.
2. **It is in order, without overlap, within the recording and at most 1024 long.** `transcribe/openai` takes an answer whose list is out of order, overlaps or leaves the recording for no transcript (`killed`), and corrects nothing. A long list is no fault: a server names a time for each break, and there can be thousands. Of more than 1024 the driver joins the 1024th and all after it into one, from its start to the last end. Nothing unread is hidden; **the last time can then cover speech that was read**. Only a list of more than 65536, the bound of the segments, is refused.
3. **It is a mark and no refusal**, as `text_unread` of the convert port is: the text that there is is good.

## Consequences

- The `build` of `transcribe/openai` changes, also for a server without the field.
- The conformance kit holds the list to these rules when a driver gives one. It cannot order lost speech, so a driver's own tests hold the rest.

## Roads not taken

| Road | Why not |
| --- | --- |
| a `bool`, as `text_unread` of the convert port | it loses the times, which are where a person listens |
| a repeated field alone | an empty list and no report look the same |
| a `bool` "reported" beside a repeated field | two fields can contradict each other |
| a refusal of the recording | the rest of the text would be lost, and noise can look like speech |
