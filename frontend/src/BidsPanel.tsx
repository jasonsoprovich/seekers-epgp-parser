import { useEffect, useMemo, useRef, useState } from "react";
import { Clipboard, Events } from "@wailsio/runtime";
import {
  CaptureBids,
  DiscardBidRound,
  EndBidRound,
  FetchKnownItems,
  GetLiveBidPushStatus,
  ItemLink,
  RemoveLiveBid,
  ResolveItem,
  ResolveNoBidRound,
  SetBidRoundItem,
  SetBidsUnsaved,
  SubmitBids,
  SwitchBidRound,
  SyncReviewLiveBids,
} from "../bindings/github.com/jasonsoprovich/seekers-epgp-parser/app";
import type { BidRound, BidRow as CapturedBidRow, ItemChoice, LiveBidPushStatus } from "../bindings/github.com/jasonsoprovich/seekers-epgp-parser/models";
import { ConfirmDialog } from "./ConfirmDialog";
import { ItemVariantPicker } from "./ItemVariantPicker";
import { MainResolveCombobox } from "./MainResolveCombobox";
import { useRoster } from "./useRoster";

const TIERS = ["High Bid", "Medium Bid", "Low Bid", "Alt Loot", "Rot (No-Drop)"];

// A manual round (no auto-capture — see onStartManualRound) never goes
// through Go's CaptureBids/SwitchBidRound, so it never gets a BidRound.roundId
// from there. Mint one the same way (an opaque, collision-resistant id, not
// parsed by anything) so it still gets task 3.1/3.5's submit-retry benefit.
function newClientRoundId(): string {
  if (typeof crypto !== "undefined" && typeof crypto.randomUUID === "function") return crypto.randomUUID();
  return `manual-${Date.now()}-${Math.random().toString(16).slice(2)}`;
}

// Bid resolution: tier always wins first (a High Bid beats any Medium/
// Low/Alt Loot bid regardless of priority), then priority breaks ties
// within the same tier. Alt Loot ranks below Low Bid even though both
// cost 10 GP today — matches the guild's own documented tier ordering
// (docs/guild-website-feasibility.md §10: "...Low Bid > Epic Drop (Alt) >
// Alt Loot").
// Rot (No-Drop) ranks below Alt Loot — it's a no-one-wanted-it cleanup
// claim, never competing for a real drop. All three of Low/Alt/Rot cost 10
// GP; the ordering only matters for Determine Winner tie-breaks.
const TIER_RANK: Record<string, number> = { "High Bid": 4, "Medium Bid": 3, "Low Bid": 2, "Alt Loot": 1, "Rot (No-Drop)": 0 };

// `characterName` is the resolution/submission identity — it's what gets
// looked up against the roster and sent to the site. `displayName` is
// frozen at capture time and always shown in the Character column, so
// resolving an unmatched row (e.g. linking "Leighi" as a new alt of main
// "Tiliki") doesn't overwrite the captured name the officer recognizes —
// the Main column is where the resolved main shows up instead.
// `manual` marks a row the officer added by hand in the review step — a
// bid the parser never caught (a tell it missed, or one called out on
// voice). It's editable the same as a captured row but its Character cell
// is a free text input rather than frozen capture text. This is the only
// place a "missed bid" is entered now: after End Round & Review, before
// Submit — a bid recorded after the item's already been awarded is useless
// because the item can't be traded anymore.
// `rowKey` is a stable React key (2026-09-10 fix). Rows used to be keyed by
// table index, and a manual row is PREPENDED — so every existing row's
// index shifted by one and React re-used each row's components (the
// Character combobox's own typed text included) for the row that moved
// into its slot. That's how the same name showed up on two rows at once
// in the 2026-09-10 screenshot. Captured rows key on what the log said;
// manual rows get a fresh id.
type BidRow = CapturedBidRow & { winner: boolean; displayName: string; manual?: boolean; rowKey: string };

let manualRowSeq = 0;
function newManualRow(): BidRow {
  manualRowSeq += 1;
  return {
    characterName: "",
    displayName: "",
    tier: "High Bid",
    occurredAt: new Date().toISOString(),
    ambiguous: false,
    rawMessage: "(added manually)",
    superseded: false,
    cancelRequested: false,
    winner: false,
    manual: true,
    rowKey: `manual-${Date.now()}-${manualRowSeq}`,
  };
}

// idle: nothing running, the manual "name it + Capture" escape hatch is shown.
// live: a round is tracking; the table refreshes itself from "bids:round"
//       events every few seconds and nothing is editable yet.
// review: the officer clicked End Round & Review — the table is frozen and
//       editable, Determine Winner / Submit apply.
type Phase = "idle" | "live" | "review";

function toReviewRows(round: BidRound | null): BidRow[] {
  return (round?.rows ?? []).map((r, i) => ({
    ...r,
    winner: false,
    displayName: r.characterName,
    rowKey: `cap-${r.characterName}|${r.occurredAt}|${r.rawMessage}|${i}`,
  }));
}

// Which rows are superseded by a later bid from the same person — recomputed
// from the current table every render rather than trusting the Go
// `superseded` flag alone, so adding or *removing* a manually added row
// re-decides who the active bid is (remove the newer row and the older one
// comes back). Identity is the resolved main when known (an alt's bid and
// the main's bid are one person), else the typed name; a blank manual row
// isn't comparable yet. Within a group the newest bid by timestamp wins,
// ties broken by table order (a manual row is appended last, so it's
// newest). Only the active bid per person feeds Determine Winner and the
// submit payload — the guild rule is "a later tell means changed my mind".
function supersededRowIndices(rows: BidRow[], resolve: (name: string) => { matched: boolean; mainCharacterName: string | null }): Set<number> {
  const groups = new Map<string, number[]>();
  rows.forEach((r, i) => {
    const name = r.characterName.trim();
    if (!name) return;
    const res = resolve(name);
    const key = (res.matched && res.mainCharacterName ? res.mainCharacterName : name).toLowerCase();
    const arr = groups.get(key);
    if (arr) arr.push(i);
    else groups.set(key, [i]);
  });

  const superseded = new Set<number>();
  const score = (i: number) => {
    const t = Date.parse(rows[i].occurredAt);
    return Number.isNaN(t) ? -Infinity : t;
  };
  for (const idxs of groups.values()) {
    if (idxs.length < 2) continue;
    let winner = idxs[0];
    for (const i of idxs) {
      if (score(i) > score(winner) || (score(i) === score(winner) && i > winner)) winner = i;
    }
    for (const i of idxs) if (i !== winner) superseded.add(i);
  }
  return superseded;
}

export function BidsPanel() {
  const [itemName, setItemName] = useState("");
  const [knownItems, setKnownItems] = useState<string[]>([]);
  const [rows, setRows] = useState<BidRow[]>([]);
  const [phase, setPhase] = useState<Phase>("idle");
  const [error, setError] = useState<string | null>(null);
  const [pending, setPending] = useState(false);
  const [capturedItem, setCapturedItem] = useState("");
  // The open/reviewed round's immutable id (remediation plan Phase 3 task
  // 3.1) — mirrors capturedItem/roundStartedAt's pattern. Carried through
  // to SubmitBids so the site can recognize a retry of this exact
  // submission instead of relying only on its item/time heuristic. Set
  // from BidRound.roundId everywhere a round is captured/switched/parked/
  // resumed; generated locally for a manual round, which Go never assigns
  // one for.
  const [capturedRoundId, setCapturedRoundId] = useState("");
  const [roundStartedAt, setRoundStartedAt] = useState<string>("");
  // Which item id the round is for (itemchoice.go) — set from BidRound.item
  // wherever a round arrives, changed by the variant picker, and sent with
  // the grats link and the submission. Null for a manual round until its
  // typed name resolves.
  const [itemChoice, setItemChoice] = useState<ItemChoice | null>(null);
  const [submitResult, setSubmitResult] = useState<string | null>(null);
  const [submitting, setSubmitting] = useState(false);
  const [tieWarning, setTieWarning] = useState<string | null>(null);
  // Rows Determine Winner couldn't rank (tier needs a pick, or no priority) —
  // they were left out of the auto-pick, so the officer must know.
  const [skipWarning, setSkipWarning] = useState<string | null>(null);
  const [winnerCount, setWinnerCount] = useState(1);
  // Rows an officer may pick by hand: only the tied rows at the winner
  // cutoff, or every active row when priorities couldn't be compared at all
  // (see determineWinner). Otherwise null — winners come from Determine
  // Winner alone. A manual round is separate (see canPick). Keyed by rowKey
  // so removing a row can't shift it onto a different one.
  const [pickable, setPickable] = useState<Set<string> | null>(null);
  const [gratsCopied, setGratsCopied] = useState(false);
  const [submitConfirmOpen, setSubmitConfirmOpen] = useState(false);
  const [rotConfirmOpen, setRotConfirmOpen] = useState(false);
  const [clearConfirmOpen, setClearConfirmOpen] = useState(false);
  // Bidder awaiting "remove from live round" confirmation (null = closed).
  const [liveRemoveName, setLiveRemoveName] = useState<string | null>(null);
  const [liveRemoving, setLiveRemoving] = useState(false);
  // A "send tells" the watcher detected while a round is already under
  // way — shown as a switch/dismiss banner rather than clobbering the
  // in-progress round. Null when there's nothing pending.
  const [pendingAnnouncement, setPendingAnnouncement] = useState<{ item: string; announcedAt: string } | null>(null);
  // Rounds auto-parked when a NEW item was announced while one was still
  // open (2026-09-10 — see the "bids:announcement" handler). Each is a
  // frozen, unsubmitted round the officer reviews and submits after the
  // current one; nothing here has reached the site's ledger yet.
  const [parkedRounds, setParkedRounds] = useState<BidRound[]>([]);
  // Brief toast naming what just got parked.
  const [parkedNotice, setParkedNotice] = useState<string | null>(null);
  // Toast shown briefly when a round auto-starts from a detected announcement.
  const [autoStarted, setAutoStarted] = useState<string | null>(null);
  // A round the officer is entering by hand (auto capture didn't run) —
  // same review table + Determine Winner + Submit, but the item name is
  // typed here and every bidder row is added manually.
  const [manualRound, setManualRound] = useState(false);
  // Set when Submit came back as a soft duplicate (409) — drives the
  // "Record anyway" prompt.
  const [dupPrompt, setDupPrompt] = useState<string | null>(null);
  // True when that 409 was the site's winner check (a losing bid outranks the
  // winner), not a same-item duplicate — changes the prompt's wording.
  const [dupIsPriority, setDupIsPriority] = useState(false);
  const roster = useRoster();

  // Recomputed on every row/roster change — see supersededRowIndices. Used
  // by Determine Winner, Submit, and the row styling so a superseded bid is
  // shown (dimmed) but never wins or gets sent to the site.
  const supersededSet = useMemo(
    () => supersededRowIndices(rows, (name) => roster.resolve(name)),
    [rows, roster.characters], // roster.resolve closes over the same index roster.characters drives
  );

  // Best-effort — Settings might not be configured yet, and a missing
  // autocomplete list shouldn't block capturing bids at all.
  useEffect(() => {
    FetchKnownItems()
      .then((items) => setKnownItems(items ?? []))
      .catch(() => setKnownItems([]));
  }, []);

  // Read the live phase from a ref inside the once-registered listeners so
  // they see the current value without re-subscribing on every change.
  const phaseRef = useRef<Phase>("idle");
  useEffect(() => {
    phaseRef.current = phase;
  }, [phase]);
  const rowsRef = useRef<BidRow[]>([]);
  useEffect(() => {
    rowsRef.current = rows;
  }, [rows]);
  const capturedItemRef = useRef("");
  useEffect(() => {
    capturedItemRef.current = capturedItem;
  }, [capturedItem]);
  const capturedRoundIdRef = useRef("");
  useEffect(() => {
    capturedRoundIdRef.current = capturedRoundId;
  }, [capturedRoundId]);
  const roundStartedAtRef = useRef("");
  useEffect(() => {
    roundStartedAtRef.current = roundStartedAt;
  }, [roundStartedAt]);
  const itemChoiceRef = useRef<ItemChoice | null>(null);
  useEffect(() => {
    itemChoiceRef.current = itemChoice;
  }, [itemChoice]);

  // Streamline (2026-09-09): entering review auto-runs Determine Winner so
  // the common case is End Round & Review -> glance -> Submit, with no
  // separate click. The officer can still re-run it (after a manual edit)
  // or check boxes by hand; a tie/ambiguity leaves nothing picked and
  // shows the same warning as before. Skipped for manual rounds — their
  // rows start blank. Ref-guarded so it fires once per review, not on
  // every row edit within review.
  const autoPickedRef = useRef(false);
  useEffect(() => {
    if (phase !== "review") {
      autoPickedRef.current = false;
      lastPickInputsRef.current = null;
      return;
    }
    if (manualRound || autoPickedRef.current || rows.length === 0) return;
    autoPickedRef.current = true;
    void determineWinner();
    // determineWinner is a stable hoisted declaration; rows are read fresh
    // when it runs (after this render commits).
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [phase, manualRound, rows.length]);

  // Everything Determine Winner ranks on: who, which tier, cancel state, and
  // which rows are superseded. Winner flags are deliberately left out, so a
  // hand Pick doesn't trigger a re-pick.
  const pickInputs = useMemo(
    () => rows.map((r, i) => `${r.rowKey}:${r.characterName.trim().toLowerCase()}|${r.tier}|${r.cancelRequested ? 1 : 0}|${supersededSet.has(i) ? 1 : 0}`).join(","),
    [rows, supersededSet],
  );
  const lastPickInputsRef = useRef<string | null>(null);

  // 2026-12-16 safety net: once the auto-pick has run, any edit that changes
  // what it ranks on (a tier picked for a "needs review" row, a resolved
  // name, a removed or added row) re-runs it. The pick used to stay as it
  // was, so fixing a row the auto-pick had skipped could leave the wrong
  // winner checked. Manual rounds are hand-picked, so they're left alone.
  useEffect(() => {
    if (phase !== "review" || manualRound || !autoPickedRef.current) return;
    if (lastPickInputsRef.current === null || lastPickInputsRef.current === pickInputs) return;
    void determineWinner(true);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [pickInputs]);

  // Feed the close-confirmation guard (LT-24): a round that's live or in
  // review is work that hasn't hit the site yet.
  useEffect(() => {
    SetBidsUnsaved(phase !== "idle" || parkedRounds.length > 0).catch(() => {});
  }, [phase, parkedRounds.length]);
  useEffect(() => () => void SetBidsUnsaved(false).catch(() => {}), []);

  // PLAN.md §15 — the app watches the log for the officer's own
  // "<item> send tells" and fires this so a round auto-starts without them
  // typing the item name or clicking Capture. If a round's already under
  // way, don't clobber it — offer a switch instead.
  useEffect(() => {
    return Events.On("bids:announcement", (ev: { data?: { itemName?: string; announcedAt?: string } }) => {
      const item = ev?.data?.itemName?.trim();
      if (!item) return;
      const announcedAt = ev?.data?.announcedAt ?? "";

      // A new item announced while a round is still LIVE (2026-09-10): the
      // old "Switch / Ignore" banner discarded the open round if clicked,
      // and lost the new item's early tells if not clicked in time. Now
      // the open round is parked automatically — frozen with every tell
      // up to this announcement — and the new item goes live from its
      // announcement time, so no tell on either side is lost. The officer
      // reviews and submits the parked round after this one.
      if (phaseRef.current === "live") {
        void switchTo(item, announcedAt);
        return;
      }
      // Same idea when the officer is mid-REVIEW of an ended round: park
      // the table exactly as they left it (edits, winner ticks and all)
      // and start the new round. Their review resumes from "Parked".
      if (phaseRef.current === "review") {
        const parked: BidRound = {
          itemName: capturedItemRef.current,
          roundId: capturedRoundIdRef.current,
          startedAt: roundStartedAtRef.current,
          rows: rowsRef.current.map(({ winner: _w, displayName: _d, manual: _m, rowKey: _k, ...r }) => r),
          live: false,
          item: itemChoiceRef.current ?? { itemId: 0, reason: "", ambiguous: false, variants: [], zone: "", killed: [] },
        };
        setParkedRounds((prev) => [...prev, parked]);
        noteParked(parked);
        setSubmitResult(null);
        setDupPrompt(null);
        setTieWarning(null);
    setSkipWarning(null);
        setSkipWarning(null);
        setGratsCopied(false);
        setManualRound(false);
        setPendingAnnouncement(null);
        setItemName(item);
        void captureFor(item, announcedAt);
        return;
      }
      setItemName(item);
      // Pass the detected line's timestamp — CaptureBids anchors the window
      // to exactly it, so a re-announcement can't fold in a finished round.
      void captureFor(item, announcedAt);
      setAutoStarted(item);
      setTimeout(() => setAutoStarted((v) => (v === item ? null : v)), 8000);
    });
  }, []);

  function noteParked(round: BidRound) {
    const n = round.rows?.length ?? 0;
    const msg = `Parked "${round.itemName || "(unnamed)"}" with ${n} bid${n === 1 ? "" : "s"} — review and submit it after this round.`;
    setParkedNotice(msg);
    setTimeout(() => setParkedNotice((v) => (v === msg ? null : v)), 12000);
  }

  // Live round -> park it, go live on the new item (Go does the cut).
  async function switchTo(nextItem: string, announcedAt: string) {
    setError(null);
    setPending(true);
    try {
      const result = await SwitchBidRound(nextItem, announcedAt);
      if (result.parked.itemName) {
        setParkedRounds((prev) => [...prev, result.parked]);
        noteParked(result.parked);
      }
      setItemName(nextItem);
      setRows(toReviewRows(result.current));
      setCapturedItem(result.current.itemName);
      setCapturedRoundId(result.current.roundId);
      setRoundStartedAt(result.current.startedAt);
      setItemChoice(result.current.item);
      setPhase("live");
      setPendingAnnouncement(null);
    } catch (err) {
      setError(String(err));
    } finally {
      setPending(false);
    }
  }

  // Bring a parked round into the review table (only from idle — one
  // round on the table at a time).
  function reviewParked(index: number) {
    const round = parkedRounds[index];
    if (!round || phase !== "idle") return;
    setParkedRounds((prev) => prev.filter((_, i) => i !== index));
    setError(null);
    setSubmitResult(null);
    setDupPrompt(null);
    setTieWarning(null);
    setSkipWarning(null);
    setGratsCopied(false);
    setManualRound(false);
    setWinnerCount(1);
    setPickable(null);
    setRows(toReviewRows(round));
    setCapturedItem(round.itemName);
    setCapturedRoundId(round.roundId);
    setRoundStartedAt(round.startedAt);
    setItemChoice(round.item);
    setItemName(round.itemName);
    setPhase("review");
  }

  function discardParked(index: number) {
    setParkedRounds((prev) => prev.filter((_, i) => i !== index));
  }

  // Whether the live round is actually reaching the site (remediation plan
  // Phase 2 task 2.5) — the table above always updates from the local log
  // regardless (see the "bids:round" listener below), so without this the
  // officer has no way to notice the site delivery side is stuck until a
  // member says the live board looks wrong. Polling GetLiveBidPushStatus is
  // a local, in-memory Wails call (livebidpush.go's status snapshot), not a
  // network request of its own.
  const [pushStatus, setPushStatus] = useState<LiveBidPushStatus | null>(null);
  useEffect(() => {
    if (phase !== "live") {
      setPushStatus(null);
      return;
    }
    let cancelled = false;
    const poll = () => {
      GetLiveBidPushStatus()
        .then((s) => {
          if (!cancelled) setPushStatus(s);
        })
        .catch(() => {});
    };
    poll();
    const id = setInterval(poll, 3000);
    return () => {
      cancelled = true;
      clearInterval(id);
    };
  }, [phase]);

  // While a round is live the Go-side poller re-emits the whole round every
  // few seconds as tells arrive. Replace the table wholesale — nothing is
  // editable in this phase, so there's nothing to merge or clobber.
  useEffect(() => {
    return Events.On("bids:round", (ev: { data?: BidRound }) => {
      if (phaseRef.current !== "live") return;
      const round = ev?.data;
      if (!round?.live) return;
      setRows(toReviewRows(round));
      setCapturedItem(round.itemName);
      setCapturedRoundId(round.roundId);
      setRoundStartedAt(round.startedAt);
      setItemChoice(round.item);
    });
  }, []);

  // A manual round's item is typed, so resolve its id as the officer types
  // (debounced; the log context is "now").
  useEffect(() => {
    if (!manualRound) return;
    const name = capturedItem.trim();
    if (!name) {
      setItemChoice(null);
      return;
    }
    let cancelled = false;
    const id = setTimeout(() => {
      ResolveItem(name, "")
        .then((c) => {
          if (!cancelled) setItemChoice(c);
        })
        .catch(() => {});
    }, 400);
    return () => {
      cancelled = true;
      clearTimeout(id);
    };
  }, [manualRound, capturedItem]);

  // The variant picker. A live round's choice lives in Go (the poller pushes
  // it to the site's board and re-emits it every tick), so tell Go too.
  function pickItemVariant(itemId: number) {
    setItemChoice((c) => (c ? { ...c, itemId, reason: "picked", ambiguous: false } : c));
    if (phase === "live") void SetBidRoundItem(capturedRoundId, itemId).catch((err) => setError(String(err)));
  }

  async function captureFor(name: string, announcedAt = "") {
    const target = name.trim();
    if (!target) return;
    setError(null);
    setSubmitResult(null);
    setTieWarning(null);
    setSkipWarning(null);
    setWinnerCount(1);
    setPickable(null);
    setPendingAnnouncement(null);
    setPending(true);
    try {
      const round = await CaptureBids(target, announcedAt);
      setRows(toReviewRows(round));
      setCapturedItem(round.itemName);
      setCapturedRoundId(round.roundId);
      setRoundStartedAt(round.startedAt);
      setItemChoice(round.item);
      setPhase("live");
    } catch (err) {
      setError(String(err));
      setRows([]);
      setPhase("idle");
    } finally {
      setPending(false);
    }
  }

  function onCapture() {
    void captureFor(itemName);
  }

  // Backup path when the auto parser didn't catch a round (no "send tells",
  // log not written, app opened late): jump straight to the review table
  // with one empty bidder row. The item name carries over from the idle
  // input if it was typed, and stays editable in the round header.
  function onStartManualRound() {
    setError(null);
    setSubmitResult(null);
    setDupPrompt(null);
    setTieWarning(null);
    setSkipWarning(null);
    setGratsCopied(false);
    setWinnerCount(1);
    setPickable(null);
    setPendingAnnouncement(null);
    setCapturedItem(itemName.trim());
    setCapturedRoundId(newClientRoundId());
    setRoundStartedAt("");
    setItemChoice(null);
    setManualRound(true);
    setRows([{ ...newManualRow(), rawMessage: "(manual round)" }]);
    setPhase("review");
  }

  async function onEndRound() {
    setPending(true);
    setError(null);
    try {
      const round = await EndBidRound();
      setRows(toReviewRows(round));
      if (round.itemName) {
        setCapturedItem(round.itemName);
        setCapturedRoundId(round.roundId);
        setItemChoice(round.item);
      }
      setPhase("review");
    } catch (err) {
      // The round still ended server-side; surface the error but let the
      // officer review whatever rows came back.
      setError(String(err));
      setPhase("review");
    } finally {
      setPending(false);
    }
  }

  function resetToIdle() {
    setRows([]);
    setPhase("idle");
    setCapturedItem("");
    setCapturedRoundId("");
    setRoundStartedAt("");
    setItemChoice(null);
    setItemName("");
    setTieWarning(null);
    setSkipWarning(null);
    setGratsCopied(false);
    setManualRound(false);
    setDupPrompt(null);
    // A duplicate-drop "2 winners" must never carry into the next item.
    setWinnerCount(1);
    setPickable(null);
  }

  // Explicit reset — a live/review round now survives a tab switch
  // (App.tsx keeps panels mounted), so the officer needs a deliberate way
  // to throw it away. Also clears the site's live round and any stale
  // error/result/announcement banners.
  function onClear() {
    // Best-effort clear of the site's live round too — a cleared round
    // shouldn't linger on /live-bids.
    void DiscardBidRound().catch(() => {});
    resetToIdle();
    setError(null);
    setSubmitResult(null);
    setPendingAnnouncement(null);
    setAutoStarted(null);
    setClearConfirmOpen(false);
  }

  // Clear throws away an in-progress round with no undo (2026-09-09
  // feedback). Confirm first when there's actually a round to lose;
  // when it's just dismissing stale banners (phase idle), skip straight
  // through.
  function onClearClick() {
    if (phase === "idle") {
      onClear();
      return;
    }
    setClearConfirmOpen(true);
  }

  const canClear = phase !== "idle" || error !== null || submitResult !== null || pendingAnnouncement !== null || dupPrompt !== null;

  function updateTier(index: number, tier: string) {
    setRows((prev) => prev.map((r, i) => (i === index ? { ...r, tier, ambiguous: false } : r)));
  }

  // Names already on the other rows (lower-cased) — the manual-row picker
  // lists them disabled so one person can't be added twice by accident.
  function takenNamesExcept(index: number): Set<string> {
    const out = new Set<string>();
    rows.forEach((r, i) => {
      if (i === index) return;
      const n = r.characterName.trim().toLowerCase();
      if (n) out.add(n);
    });
    return out;
  }

  function resolveIdentity(index: number, characterName: string) {
    setRows((prev) => prev.map((r, i) => (i === index ? { ...r, characterName } : r)));
  }

  // Remove a bidder while the round is still LIVE (e.g. a tell sent to the
  // wrong officer for the wrong item). Go drops their tells from the round
  // and the next push takes them off /live-bids too; a new tell from them
  // brings them back. The review table's Remove (below) is unchanged.
  async function confirmLiveRemove() {
    if (!liveRemoveName) return;
    setLiveRemoving(true);
    try {
      const round = await RemoveLiveBid(capturedRoundId, liveRemoveName);
      if (phaseRef.current === "live" && round?.live) setRows(toReviewRows(round));
      setLiveRemoveName(null);
    } catch (err) {
      setError(String(err));
      setLiveRemoveName(null);
    } finally {
      setLiveRemoving(false);
    }
  }

  function removeRow(index: number) {
    const next = rows.filter((_, i) => i !== index);
    setRows(next);
    // Keep the site's /live-bids card in step with the review table — before
    // this, a bid removed here stayed on the board (for good, if the round
    // was then resolved as rot). A manual round was never on the board.
    if (phase === "review" && !manualRound && capturedItem.trim()) {
      const entries = next
        .filter((r) => r.characterName.trim() && TIERS.includes(r.tier))
        .map((r) => ({ characterName: r.characterName, tier: r.tier, occurredAt: r.occurredAt }));
      void SyncReviewLiveBids(capturedItem, itemChoice?.itemId ?? 0, entries).catch(() => {});
    }
  }

  // Add a blank row for a bid the capture missed. Stamped with the current
  // time (not the round start) so it counts as this person's newest bid —
  // if they already have a captured tell, this manual entry supersedes it
  // (supersededRowIndices), matching "a later bid means changed my mind".
  // Still inside the raid-night window the site's bids route accepts. Tier
  // defaults to High Bid; the name is a combobox over the roster (pick an
  // alt and the Main column fills itself) that also takes a free-typed
  // name, resolved exactly like a captured row.
  //
  // Prepended, not appended (2026-09-09 sim feedback) — a just-added row
  // the officer needs to fill in belongs at the top where it's visible,
  // not scrolled off the bottom of a 15-row table. The `now` timestamp
  // still makes it supersede any earlier tell from the same person
  // regardless of table position.
  function addManualRow() {
    setTieWarning(null);
    setSkipWarning(null);
    setGratsCopied(false);
    setRows((prev) => [newManualRow(), ...prev]);
  }

  function setManualName(index: number, name: string) {
    setRows((prev) => prev.map((r, i) => (i === index ? { ...r, characterName: name, displayName: name } : r)));
  }

  // Winners come from Determine Winner (tier, then priority, capped at
  // "Winners"). A hand pick is only offered where that can't decide —
  // an exact tie at the cutoff, priorities that couldn't be compared, or a
  // manual round with no captured tells — and never for a superseded or
  // cancel-requested bid. A row click used to toggle winner on any row
  // (including via the raw-message cell), which let an officer add a second
  // winner past the count and past priority (9/28, Hawthor).
  function canPick(index: number): boolean {
    const r = rows[index];
    if (!r || supersededSet.has(index) || r.cancelRequested) return false;
    return manualRound || (pickable?.has(r.rowKey) ?? false);
  }

  function pickWinner(index: number) {
    const row = rows[index];
    if (!row || !canPick(index)) return;
    if (!row.winner) {
      const current = rows.filter((r, i) => r.winner && !supersededSet.has(i)).length;
      if (current >= winnerCount) {
        setError(`Already ${current} winner${current === 1 ? "" : "s"} marked — unpick one first, or raise “Winners” if this is a duplicate drop.`);
        return;
      }
    }
    setError(null);
    setTieWarning(null);
    setSkipWarning(null);
    setGratsCopied(false);
    setRows((prev) => prev.map((r, i) => (i === index ? { ...r, winner: !r.winner } : r)));
  }

  // Picks the top `winnerCount` bids by tier rank then priority — covers
  // a duplicate drop (same item, multiple copies) with more than one
  // winner. If the cutoff between the last included and first excluded
  // bid is an exact tie on both tier and priority, nothing is
  // auto-selected — that's a real ambiguity the officer has to resolve by
  // hand (checking the boxes directly), not something to guess at.
  const [determining, setDetermining] = useState(false);

  async function determineWinner(afterEdit = false) {
    lastPickInputsRef.current = pickInputs;
    setTieWarning(null);
    setSkipWarning(null);
    setGratsCopied(false);
    // Pull a fresh roster first: if another officer finalized an item
    // seconds ago, the winner's GP is already charged and their priority
    // has dropped. Using the app-startup roster cache here would let a
    // high-priority main sweep a second item off a stale number. Falls
    // back to the cached resolver if the refetch fails.
    let resolvePriority = roster.resolve;
    setDetermining(true);
    try {
      resolvePriority = await roster.refetch();
    } catch {
      // stale-cache fallback — better than blocking the officer entirely
    } finally {
      setDetermining(false);
    }

    const eligible = rows
      .map((r, i) => ({ i, r, priority: resolvePriority(r.characterName).priorityRating, rank: TIER_RANK[r.tier] }))
      .filter((e): e is { i: number; r: BidRow; priority: number; rank: number } =>
        // A bid the bidder asked to cancel isn't auto-picked — the officer
        // decides whether it stands (and can still check its box by hand).
        !supersededSet.has(e.i) && !e.r.cancelRequested && e.rank !== undefined && e.priority !== null,
      );

    // Rows that are still live bids but couldn't be ranked — say so, instead
    // of silently picking among the rest.
    const skipped = rows
      .map((r, i) => ({ r, i }))
      .filter(({ r, i }) => !supersededSet.has(i) && !r.cancelRequested)
      .filter(({ r }) => TIER_RANK[r.tier] === undefined || resolvePriority(r.characterName).priorityRating === null)
      .map(({ r }) =>
        TIER_RANK[r.tier] === undefined ? `${r.characterName || "(unnamed row)"} (pick a tier)` : `${r.characterName} (no priority — check the name)`,
      );
    if (skipped.length > 0) {
      setSkipWarning(`Left out of the winner pick: ${skipped.join(", ")}. Fix the row and the winner is re-checked automatically.`);
    } else if (afterEdit) {
      setSkipWarning(null);
    }

    if (eligible.length === 0) {
      setTieWarning("No active row has both a resolved tier and a known priority to compare — pick a tier for each row and check the roster loaded. You can Pick a winner by hand below.");
      setRows((prev) => prev.map((r) => ({ ...r, winner: false })));
      setPickable(new Set(rows.filter((r, i) => !supersededSet.has(i) && !r.cancelRequested).map((r) => r.rowKey)));
      return;
    }

    const sorted = eligible.slice().sort((a, b) => b.rank - a.rank || b.priority - a.priority);
    const n = Math.min(Math.max(1, winnerCount), sorted.length);
    const cutoff = sorted[n - 1];
    const nextAfterCutoff = sorted[n];

    if (nextAfterCutoff && nextAfterCutoff.rank === cutoff.rank && nextAfterCutoff.priority === cutoff.priority) {
      const tiedRows = sorted.filter((e) => e.rank === cutoff.rank && e.priority === cutoff.priority);
      // Everyone strictly ahead of the tie still wins outright; only the
      // remaining slots are left for the officer to fill from the tied rows.
      const ahead = sorted.filter((e) => e.rank > cutoff.rank || (e.rank === cutoff.rank && e.priority > cutoff.priority));
      const slots = n - ahead.length;
      const aheadIndices = new Set(ahead.map((e) => e.i));
      setTieWarning(
        `Exact tie on tier and priority at the cutoff for winner #${n}, between: ${tiedRows.map((e) => e.r.characterName).join(", ")}. ` +
          `Use Pick to choose ${slots} of them.`,
      );
      setRows((prev) => prev.map((r, i) => ({ ...r, winner: aheadIndices.has(i) })));
      setPickable(new Set(tiedRows.map((e) => e.r.rowKey)));
      return;
    }

    setPickable(null);
    const winnerIndices = new Set(sorted.slice(0, n).map((e) => e.i));
    setRows((prev) => prev.map((r, i) => ({ ...r, winner: winnerIndices.has(i) })));
  }

  // Plain text — shown on screen (the "Winner(s): ..." preview line and the
  // post-submit note). The actual in-game-pasteable version, with the item
  // rendered as a clickable link, is built separately by gratsMessageLinked
  // for the clipboard only: control characters in a link would just show as
  // boxes/garbage if put on screen here.
  function gratsMessage(winners: BidRow[]): string {
    return `Grats ${winners.map((r) => r.characterName).join(", ")} on ${capturedItem}, ${gratsDetail(winners)}.`;
  }

  // The ", 12 total bids and won with a Medium Bid at 2.5431 priority" part
  // of the grats line. Total bids = every active (non-superseded) row, the
  // same count the submit confirm dialog shows. With more than one winner
  // each winner gets their own tier/priority. Priority is left out if the
  // roster has no rating for that character. Some players see "2 5431":
  // their own EQ client scrubs punctuation between digits on RECEIVE (likely
  // the profanity filter) and does it to a comma too, so the format can't
  // fix it. Keep the plain dot.
  function gratsDetail(winners: BidRow[]): string {
    const totalBids = rows.filter((_, i) => !supersededSet.has(i)).length;
    const total = `${totalBids} total bid${totalBids === 1 ? "" : "s"}`;
    const wonWith = (r: BidRow): string => {
      const article = /^[aeiou]/i.test(r.tier) ? "an" : "a";
      const priority = roster.resolve(r.characterName).priorityRating;
      return `won with ${article} ${r.tier}${priority !== null ? ` at ${priority.toFixed(4)} priority` : ""}`;
    };
    if (winners.length === 1) return `${total} and ${wonWith(winners[0])}`;
    return `${total}; ${winners.map((r) => `${r.characterName} ${wonWith(r)}`).join(", ")}`;
  }

  // Same message, but with the item name resolved to an in-game clickable
  // link (Go's ItemLink -> internal/items.Match) so pasting it in guild/
  // raid chat renders the item as a link the way a real drop announcement
  // does, instead of as plain text. Falls back to the plain name if the
  // item can't be matched.
  async function gratsMessageLinked(winners: BidRow[]): Promise<string> {
    const linkedItem = await ItemLink(capturedItem, itemChoice?.itemId ?? 0).catch(() => capturedItem);
    return `Grats ${winners.map((r) => r.characterName).join(", ")} on ${linkedItem}, ${gratsDetail(winners)}.`;
  }

  async function onCopyGrats() {
    if (winners.length === 0) return;
    await Clipboard.SetText(await gratsMessageLinked(winners));
    setGratsCopied(true);
  }

  // Non-cancelled losing bids that outrank a checked winner: a higher tier,
  // or the same tier at a higher priority. Mirrors the site's own check
  // (finalizeBidRound) so the officer sees it before Submit, not after.
  // A loser on the winner's own account (alt + main both bid) doesn't count.
  function priorityConflicts(): string[] {
    const active = rows.filter((_, i) => !supersededSet.has(i));
    const account = (name: string) => (roster.resolve(name).mainCharacterName ?? name).toLowerCase();
    const won = active.filter((r) => r.winner);
    const wonAccounts = new Set(won.map((w) => account(w.characterName)));
    const out: string[] = [];
    for (const l of active) {
      if (l.winner || l.cancelRequested || wonAccounts.has(account(l.characterName))) continue;
      const lr = TIER_RANK[l.tier];
      if (lr === undefined) continue;
      const lp = roster.resolve(l.characterName).priorityRating;
      const beaten = won.find((w) => {
        const wr = TIER_RANK[w.tier];
        if (wr === undefined) return false;
        const wp = roster.resolve(w.characterName).priorityRating;
        return lr > wr || (lr === wr && lp !== null && wp !== null && lp > wp);
      });
      if (beaten) {
        const fmt = (p: number | null) => (p === null ? "no priority" : p.toFixed(4));
        out.push(
          `${l.characterName} (${l.tier}, ${fmt(lp)}) outranks ${beaten.characterName} (${beaten.tier}, ${fmt(roster.resolve(beaten.characterName).priorityRating)})`,
        );
      }
    }
    return out;
  }

  // Same client-side checks onSubmit runs, pulled out so "Submit to site"
  // can validate before popping the confirm dialog rather than after.
  function validateForSubmit(): string | null {
    if (rows.length === 0) return "No bids to submit.";
    if (!capturedItem.trim()) return "Name the item this round is for before submitting.";
    const activeRows = rows.filter((_, i) => !supersededSet.has(i));
    const invalid = activeRows.filter((r) => !TIERS.includes(r.tier));
    if (invalid.length > 0) return `Pick a tier for: ${invalid.map((r) => r.characterName || "(unnamed row)").join(", ")} before submitting.`;
    if (activeRows.filter((r) => r.winner).length === 0)
      return "Mark at least one row as the winner before submitting — click Re-check Winner.";
    if (activeRows.some((r) => !r.characterName.trim())) return "Fill in the character name for every manually added row, or remove it.";
    const activeWinners = activeRows.filter((r) => r.winner);
    if (activeWinners.length > winnerCount) {
      return `${activeWinners.length} winners are marked but “Winners” is set to ${winnerCount} — raise it only for a duplicate drop, otherwise unpick the extra row(s).`;
    }
    const cancelledWinner = activeWinners.find((r) => r.cancelRequested);
    if (cancelledWinner) {
      return `${cancelledWinner.characterName} asked to cancel their bid — Remove that row (or add the bid back manually) before submitting.`;
    }
    return null;
  }

  function onSubmitClick() {
    const err = validateForSubmit();
    if (err) {
      setError(err);
      return;
    }
    setError(null);
    setSubmitConfirmOpen(true);
  }

  async function onSubmit(confirmDuplicate = false, confirmPriorityOverride = false) {
    if (rows.length === 0) return;
    // Same checks the confirm dialog ran (including the winner-count and
    // cancelled-bid rules) — "Record anyway" must not be a way around them.
    const invalid = validateForSubmit();
    if (invalid) {
      setError(invalid);
      return;
    }
    // A bid superseded by a later one from the same person is never sent —
    // only the person's active bid is recorded (guild rule: last tell wins).
    const activeRows = rows.filter((_, i) => !supersededSet.has(i));
    const activeWinners = activeRows.filter((r) => r.winner);
    setSubmitting(true);
    setSubmitResult(null);
    setError(null);
    if (!confirmDuplicate) setDupPrompt(null);
    try {
      // A "cancel requested" row is sent as cancelled (2026-12-16): the site
      // records it as Cancelled, not Lost, so Bids History doesn't show it
      // as a passed-over bid. validateForSubmit already blocks a cancelled
      // winner.
      const entries = activeRows.map((r) => ({
        characterName: r.characterName,
        tier: r.tier,
        occurredAt: r.occurredAt,
        isWinner: r.winner,
        cancelled: !!r.cancelRequested && !r.winner,
      }));
      const result = await SubmitBids(capturedItem, capturedRoundId, itemChoice?.itemId ?? 0, entries, confirmDuplicate, confirmPriorityOverride);
      // Site rejected it as a likely double-click of a same-item finalize
      // within 12h. Not an error — offer "Record anyway" (a boss really can
      // drop the same item twice a night). Close the confirm dialog so the
      // "Record anyway" banner is what's on screen.
      if (result.duplicate) {
        setSubmitConfirmOpen(false);
        setDupIsPriority(!!result.priorityConflict);
        setDupPrompt(result.duplicateMessage || `"${capturedItem}" was already recorded recently.`);
        return;
      }
      // Streamline (2026-09-09): copy the grats line automatically on a
      // successful submit — it used to be a separate button the officer had
      // to remember. Compute it before resetToIdle() clears capturedItem.
      const grats = gratsMessage(activeWinners); // plain, for the note below
      let gratsNote = "";
      try {
        await Clipboard.SetText(await gratsMessageLinked(activeWinners));
        gratsNote = ` — "${grats}" copied to clipboard.`;
      } catch {
        gratsNote = ` — couldn't copy the grats line; it's: ${grats}`;
      }
      const notes: string[] = [];
      const unmatched = result.unmatched ?? [];
      const invalidTiers = result.invalidTiers ?? [];
      if (unmatched.length > 0) notes.push(`no character match: ${unmatched.join(", ")}`);
      if (invalidTiers.length > 0) notes.push(`invalid tier: ${invalidTiers.join(", ")}`);
      const supersededCount = rows.length - activeRows.length;
      if (supersededCount > 0) notes.push(`${supersededCount} superseded bid(s) not sent`);
      const cancelledCount = entries.filter((e) => e.cancelled).length;
      const lostCount = result.inserted - activeWinners.length - cancelledCount;
      setSubmitResult(
        `Recorded ${result.inserted} bid(s) on ${capturedItem} — ${activeWinners.length} won (GP charged), ${lostCount} lost (no GP charge)${cancelledCount > 0 ? `, ${cancelledCount} cancelled` : ""}.${notes.length > 0 ? " — " + notes.join("; ") : ""}${gratsNote}`,
      );
      if (result.inserted > 0) setKnownItems((prev) => (prev.includes(capturedItem) ? prev : [...prev, capturedItem].sort()));
      resetToIdle();
    } catch (err) {
      setError(String(err));
    } finally {
      setSubmitting(false);
      setSubmitConfirmOpen(false);
    }
  }

  async function onResolveRot() {
    setSubmitting(true);
    setError(null);
    try {
      await ResolveNoBidRound(capturedItem, capturedRoundId);
      resetToIdle();
      setSubmitResult(`No bids recorded for ${capturedItem}; resolved as rot loot. Record any looter's GP as a linked manual entry on the site.`);
    } catch (err) {
      setError(String(err));
    } finally {
      setRotConfirmOpen(false);
      setSubmitting(false);
    }
  }

  const winners = rows.filter((r, i) => r.winner && !supersededSet.has(i));
  const submitConflicts = submitConfirmOpen ? priorityConflicts() : [];
  const submitCancelled = submitConfirmOpen
    ? rows.filter((r, i) => !supersededSet.has(i) && r.cancelRequested && !r.winner).map((r) => r.characterName)
    : [];
  const startedLabel = roundStartedAt ? new Date(roundStartedAt).toLocaleTimeString() : "";

  return (
    <div>
      <div className="panel-header">
        <h2>Bids</h2>
        <button className="secondary" onClick={onClearClick} disabled={submitting || pending || !canClear}>
          Clear
        </button>
      </div>

      {error && <div className="error">{error}</div>}
      {tieWarning && <div className="warning">{tieWarning}</div>}
      {skipWarning && phase === "review" && <div className="warning">{skipWarning}</div>}
      {submitResult && <div className="success">{submitResult}</div>}
      {dupPrompt && (
        <div className="warning" style={{ display: "flex", alignItems: "center", gap: 12, justifyContent: "space-between" }}>
          <span>{dupIsPriority ? dupPrompt : `${dupPrompt} If this item genuinely dropped again, record it anyway.`}</span>
          <span style={{ display: "flex", gap: 8, flexShrink: 0 }}>
            <button className="primary" onClick={() => void onSubmit(true)} disabled={submitting}>
              {submitting ? "Recording…" : "Record anyway"}
            </button>
            <button className="secondary" onClick={() => setDupPrompt(null)}>
              Cancel
            </button>
          </span>
        </div>
      )}
      {roster.error && (
        <div className="warning">
          Couldn't load the roster for Main/Priority lookup: {roster.error}{" "}
          <button className="secondary" style={{ marginLeft: 8 }} onClick={roster.reload} disabled={roster.loading}>
            {roster.loading ? "Retrying…" : "Retry"}
          </button>
        </div>
      )}

      {phase === "review" && winners.length > 0 && (
        <div className="winner-summary">
          <div>
            <strong>Winner{winners.length > 1 ? "s" : ""}:</strong> {gratsMessage(winners)}
          </div>
          <span style={{ color: "#9ca3af", fontSize: 12, flexShrink: 0 }}>
            {gratsCopied ? "Copied ✓" : "Copies to clipboard on Submit"}
            {!gratsCopied && (
              <button className="secondary" style={{ marginLeft: 8 }} onClick={onCopyGrats}>
                Copy now
              </button>
            )}
          </span>
        </div>
      )}

      <datalist id="known-items">
        {knownItems.map((name) => (
          <option key={name} value={name} />
        ))}
      </datalist>

      {phase === "idle" && (
        <>
          <div className="toolbar">
            <input
              type="text"
              list="known-items"
              placeholder="Item name (e.g. Soul Essence of Aten Ha Ra)"
              value={itemName}
              onChange={(e) => setItemName(e.target.value)}
              style={{ minWidth: 320 }}
            />
            <button className="primary" onClick={onCapture} disabled={pending || !itemName.trim()}>
              {pending ? "Starting…" : "Capture Bids"}
            </button>
            <button className="secondary" onClick={onStartManualRound} disabled={pending} title="Enter a round by hand — backup for when the log capture doesn't fire">
              Start manual round
            </button>
          </div>

          <div className="warning">
            Say "&lt;item&gt; send tells" in guild chat — the app starts tracking that round automatically and pushes bids to the site live.
            No need to type the item or click Capture (that button is for when you announced before opening the app). <strong>Start manual
            round</strong> is the fallback: type the item and each bidder's name yourself, then Determine Winner and Submit as normal.
          </div>
        </>
      )}

      {autoStarted && (
        <div className="success">
          Auto-started bids for <strong>{autoStarted}</strong> from your announcement. It's tracking live now — click End Round &amp; Review
          when calls are done.
        </div>
      )}

      {parkedNotice && <div className="success">{parkedNotice}</div>}

      {pendingAnnouncement && (
        <div className="warning" style={{ display: "flex", alignItems: "center", gap: 12, justifyContent: "space-between" }}>
          <span>
            <strong>{pendingAnnouncement.item}</strong> was announced. Finish or park the current round first.
          </span>
          <button className="secondary" onClick={() => setPendingAnnouncement(null)}>
            Dismiss
          </button>
        </div>
      )}

      {parkedRounds.length > 0 && (
        <div className="warning">
          <div style={{ marginBottom: 6 }}>
            <strong>
              {parkedRounds.length} parked round{parkedRounds.length === 1 ? "" : "s"}
            </strong>{" "}
            — not submitted yet. {phase === "idle" ? "Review each one to pick its winner and submit." : "Finish the current round to review them."}
          </div>
          {parkedRounds.map((r, i) => (
            <div key={`${r.itemName}-${r.startedAt}-${i}`} style={{ display: "flex", alignItems: "center", gap: 10, padding: "4px 0" }}>
              <span style={{ flex: 1 }}>
                <strong>{r.itemName || "(unnamed item)"}</strong>{" "}
                <span style={{ color: "#9ca3af" }}>
                  · {r.rows?.length ?? 0} bid{(r.rows?.length ?? 0) === 1 ? "" : "s"}
                </span>
              </span>
              <button className="primary" disabled={phase !== "idle" || pending} onClick={() => reviewParked(i)}>
                Review &amp; submit
              </button>
              <button className="danger" onClick={() => discardParked(i)} title="Throw this parked round away — nothing was recorded">
                Discard
              </button>
            </div>
          ))}
        </div>
      )}

      {(phase === "live" || phase === "review") && (
        <div className={phase === "live" ? "round-card round-card-live" : "round-card"}>
          <div style={{ display: "flex", alignItems: "center", gap: 10, flexWrap: "wrap" }}>
            <span className={phase === "live" ? "live-pill" : "live-pill idle"}>
              <span className="live-dot" />
              {phase === "live" ? "LIVE" : manualRound ? "MANUAL" : "REVIEW"}
            </span>
            {manualRound ? (
              <input
                type="text"
                list="known-items"
                placeholder="Item name"
                value={capturedItem}
                onChange={(e) => setCapturedItem(e.target.value)}
                style={{ minWidth: 280, fontSize: 15 }}
              />
            ) : (
              <strong style={{ fontSize: 15 }}>{capturedItem || "—"}</strong>
            )}
            <ItemVariantPicker choice={itemChoice} onPick={pickItemVariant} />
            <span style={{ color: "#9ca3af", fontSize: 13 }}>
              {!manualRound && startedLabel && `started ${startedLabel} · `}
              {rows.length} bid{rows.length === 1 ? "" : "s"}
              {phase === "live" && " · watching…"}
            </span>
            {phase === "live" && (
              <span
                style={{
                  fontSize: 12,
                  color: pushStatus?.pendingRetry ? "#f59e0b" : pushStatus?.lastDeliveredAt ? "#6b7280" : "#9ca3af",
                }}
                title={pushStatus?.pendingRetry ? pushStatus.lastError : undefined}
              >
                {pushStatus?.pendingRetry
                  ? "⚠ site connection trouble — retrying"
                  : pushStatus?.lastDeliveredAt
                    ? "✓ live board synced"
                    : "connecting to site…"}
              </span>
            )}
            {phase === "live" && (
              <button className="primary" style={{ marginLeft: "auto" }} onClick={onEndRound} disabled={pending}>
                {pending ? "Ending…" : "End Round & Review"}
              </button>
            )}
          </div>
        </div>
      )}

      {phase === "review" && rows.length > 0 && (
        <div className="toolbar">
          <label style={{ display: "flex", alignItems: "center", gap: 6, fontSize: 13, color: "#9ca3af" }}>
            Winners:
            <input
              type="text"
              inputMode="numeric"
              value={winnerCount}
              onChange={(e) => setWinnerCount(Math.max(1, Number(e.target.value.replace(/\D/g, "")) || 1))}
              style={{ width: 40, textAlign: "center" }}
              title="How many winners to pick — more than 1 for a duplicate drop"
            />
          </label>
          <button
            className="secondary"
            onClick={() => void determineWinner()}
            disabled={determining}
            title="Auto-picks the winner by tier then priority. Runs once automatically when you End Round & Review — click again after any manual edit."
          >
            {determining ? "Checking priority…" : `Re-check Winner${winnerCount > 1 ? "s" : ""}`}
          </button>
          <button className="secondary" onClick={addManualRow} title={manualRound ? "Add another bidder" : "Add a bid the capture missed — before you Submit"}>
            {manualRound ? "+ Add bidder" : "+ Add bid manually"}
          </button>
          <button
            className="primary"
            onClick={onSubmitClick}
            disabled={submitting || winners.length === 0}
            title={winners.length === 0 ? "No winner yet — click Re-check Winner" : undefined}
          >
            {submitting ? "Submitting…" : "Submit to site"}
          </button>
          <button className="secondary" onClick={onClearClick} disabled={submitting}>
            Clear
          </button>
        </div>
      )}

      {phase === "review" && rows.length === 0 && (
        <div className="toolbar">
          <button className="primary" onClick={() => setRotConfirmOpen(true)} disabled={submitting || !capturedItem.trim()}>
            Resolve as rot loot
          </button>
          <button className="secondary" onClick={addManualRow}>
            {manualRound ? "+ Add bidder" : "+ Add bid manually"}
          </button>
          <button className="secondary" onClick={onClearClick} disabled={submitting}>
            Clear
          </button>
        </div>
      )}

      {(phase === "live" || phase === "review") && rows.length > 0 && (
        <table className="col-fixed">
          <colgroup>
            <col style={{ width: "14%" }} />
            <col style={{ width: "14%" }} />
            <col style={{ width: "8%" }} />
            <col style={{ width: "9%" }} />
            <col style={{ width: "14%" }} />
            <col />
            <col style={{ width: "8%" }} />
          </colgroup>
          <thead>
            <tr>
              <th>Character</th>
              <th>Main</th>
              <th>Priority</th>
              <th>Time</th>
              <th>Tier</th>
              <th>Raw message</th>
              <th></th>
            </tr>
          </thead>
          <tbody>
            {rows.map((r, i) => {
              const resolved = roster.resolve(r.characterName);
              const live = phase === "live";
              const isSuperseded = supersededSet.has(i);
              const cancelReq = !!r.cancelRequested && !isSuperseded;
              const pickAllowed = !live && canPick(i);
              return (
                <tr
                  key={r.rowKey}
                  className={[
                    r.ambiguous || cancelReq ? "ambiguous" : "",
                    isSuperseded ? "superseded" : "",
                    r.winner && !isSuperseded ? "winner" : "",
                  ]
                    .join(" ")
                    .trim()}
                  title={
                    live
                      ? undefined
                      : isSuperseded
                        ? "Superseded by a later bid from the same person — remove the newer row to bring this one back"
                        : cancelReq
                          ? "This bidder said “cancel my bid” — Remove the row, or add the bid back manually if the cancel was a mistake"
                          : undefined
                  }
                >
                  <td onClick={r.manual && !live ? (e) => e.stopPropagation() : undefined}>
                    {r.manual && !live ? (
                      // Pick-from-roster combobox (2026-09-09 feedback:
                      // match the Attendance manual add). Picking an
                      // existing character sets the bid's character and the
                      // Main column auto-fills; a typed name that isn't in
                      // the roster offers "+ as a new alt/main".
                      <MainResolveCombobox
                        value={r.characterName}
                        roster={roster}
                        onResolved={(name) => setManualName(i, name)}
                        onError={setError}
                        taken={takenNamesExcept(i)}
                      />
                    ) : (
                      r.displayName
                    )}
                  </td>
                  <td onClick={(e) => e.stopPropagation()} style={{ color: resolved.matched ? "#9ca3af" : "#f87171" }}>
                    {resolved.matched ? (
                      // Auto-filled from the roster once field 1 resolves —
                      // shown as plain text, nothing to do here.
                      resolved.mainCharacterName
                    ) : live ? (
                      <span style={{ color: "#f87171" }}>no match</span>
                    ) : (
                      <MainResolveCombobox
                        playedName={r.characterName}
                        roster={roster}
                        onResolved={(canonicalName) => resolveIdentity(i, canonicalName)}
                        onError={setError}
                      />
                    )}
                  </td>
                  {/* 4 dp to match the website's roster/ledger (post-live-test-1 LT-16) */}
                  <td style={{ color: "#9ca3af" }}>{resolved.priorityRating !== null ? resolved.priorityRating.toFixed(4) : "—"}</td>
                  <td>{new Date(r.occurredAt).toLocaleTimeString()}</td>
                  <td onClick={(e) => e.stopPropagation()}>
                    {live ? (
                      <span style={{ color: r.ambiguous ? "#fbbf24" : "#d1d5db" }}>{r.tier || "—"}</span>
                    ) : (
                      <select value={TIERS.includes(r.tier) ? r.tier : ""} onChange={(e) => updateTier(i, e.target.value)}>
                        {!TIERS.includes(r.tier) && (
                          <option value="" disabled>
                            {r.tier || "pick one"}
                          </option>
                        )}
                        {TIERS.map((t) => (
                          <option key={t} value={t}>
                            {t}
                          </option>
                        ))}
                      </select>
                    )}
                    {r.ambiguous && <span className="badge ambiguous" style={{ marginLeft: 6 }}>needs review</span>}
                    {cancelReq && <span className="badge ambiguous" style={{ marginLeft: 6 }}>cancel requested</span>}
                    {isSuperseded && <span className="badge superseded" style={{ marginLeft: 6 }}>superseded</span>}
                  </td>
                  <td style={{ color: "#6b7280" }}>{r.rawMessage}</td>
                  <td>
                    {pickAllowed && (
                      <button
                        className="secondary"
                        style={{ marginRight: 6 }}
                        onClick={() => pickWinner(i)}
                        title={r.winner ? "Unpick this bid" : "Pick this bid as a winner (limited to the Winners count)"}
                      >
                        {r.winner ? "Unpick" : "Pick"}
                      </button>
                    )}
                    {!live ? (
                      <button className="danger" onClick={() => removeRow(i)}>
                        Remove
                      </button>
                    ) : (
                      <button
                        className="danger"
                        onClick={() => setLiveRemoveName(r.characterName)}
                        title="Take this bidder off the live round and the site's live-bids board"
                      >
                        Remove
                      </button>
                    )}
                  </td>
                </tr>
              );
            })}
          </tbody>
        </table>
      )}

      {phase === "live" && rows.length === 0 && (
        <div className="empty">Tracking {capturedItem} — bids will appear here as members send tells.</div>
      )}
      {phase === "review" && rows.length === 0 && <div className="empty">No bids were captured for this round.</div>}
      {phase === "idle" && !error && !autoStarted && (
        <div className="empty">Name the item and click Capture Bids, or just announce "&lt;item&gt; send tells" in game.</div>
      )}

      <ConfirmDialog
        open={submitConfirmOpen}
        title="Submit this round to the site?"
        confirmLabel={submitConflicts.length > 0 ? "Submit anyway" : "Submit & charge GP"}
        busy={submitting}
        onCancel={() => setSubmitConfirmOpen(false)}
        onConfirm={() => void onSubmit(false, submitConflicts.length > 0)}
        body={
          <>
            <p style={{ margin: "0 0 8px" }}>
              <strong>{capturedItem || "(unnamed item)"}</strong> — recording {rows.filter((_, i) => !supersededSet.has(i)).length} bid(s).
            </p>
            <p style={{ margin: "0 0 8px" }}>
              Winner{winners.length > 1 ? "s" : ""} (GP charged):{" "}
              <strong>{winners.map((r) => r.characterName).join(", ") || "—"}</strong>
            </p>
            {submitCancelled.length > 0 && (
              <p style={{ margin: "0 0 8px" }}>
                Recorded as cancelled (no GP, not counted): <strong>{submitCancelled.join(", ")}</strong>
              </p>
            )}
            {submitConflicts.length > 0 && (
              <div className="warning" style={{ margin: "0 0 8px" }}>
                <strong>Check the winner.</strong> {submitConflicts.join("; ")}. If that bidder cancelled, Remove or fix their row; submit
                anyway only if this pick is intended.
              </div>
            )}
            <p style={{ margin: 0, color: "#9ca3af" }}>
              This updates the live-bids board, writes the ledger rows, and copies the grats line to your clipboard.
            </p>
          </>
        }
      />
      <ConfirmDialog
        open={rotConfirmOpen}
        title="Resolve this round as rot loot?"
        confirmLabel="Resolve as rot"
        busy={submitting}
        onCancel={() => setRotConfirmOpen(false)}
        onConfirm={() => void onResolveRot()}
        body="No bids or GP charges will be recorded. If someone loots the item, add their Rot (No-Drop) GP entry on the site and link it to this event."
      />

      <ConfirmDialog
        open={liveRemoveName !== null}
        title={`Remove ${liveRemoveName ?? ""}'s bid?`}
        confirmLabel="Remove bid"
        busy={liveRemoving}
        onCancel={() => setLiveRemoveName(null)}
        onConfirm={() => void confirmLiveRemove()}
        body={
          <>
            <p style={{ margin: "0 0 8px" }}>
              This takes <strong>{liveRemoveName}</strong> off the live <strong>{capturedItem}</strong> round: every bid they&apos;ve sent so
              far is dropped here and from the site&apos;s live-bids board within a few seconds.
            </p>
            <p style={{ margin: 0, color: "#9ca3af" }}>
              If they send a new tell for this item afterwards, they&apos;ll show up again. Use this for a tell meant for a different item or
              officer.
            </p>
          </>
        }
      />
      <ConfirmDialog
        open={clearConfirmOpen}
        title="Discard this round?"
        confirmLabel="Discard round"
        onCancel={() => setClearConfirmOpen(false)}
        onConfirm={onClear}
        body={
          <>
            <p style={{ margin: "0 0 8px" }}>
              This throws away{" "}
              <strong>
                {capturedItem ? `the "${capturedItem}" round` : "the current round"}
                {rows.length > 0 ? ` (${rows.length} bid${rows.length === 1 ? "" : "s"})` : ""}
              </strong>{" "}
              and clears it from the live-bids board.
            </p>
            <p style={{ margin: 0, color: "#fbbf24" }}>There is no undo — captured bids can&apos;t be recovered.</p>
          </>
        }
      />
    </div>
  );
}
