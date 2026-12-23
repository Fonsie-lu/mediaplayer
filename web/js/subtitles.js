// Text subtitles for the player page, drawn by the browser itself through a
// TextTrack — so they work the same over a direct file and an HLS stream, move
// out of the way of the native controls, and survive fullscreen. (Bitmap tracks
// have no text to give it; the server burns those into the video instead.)
//
//   position()             where playback is, or is about to start
//   load(source, t, signal) fetches cues: {start, end, cues}. An embedded track
//                          arrives in windows around the playhead, because
//                          extracting one means the server reading the video
//                          file; a sidecar file arrives whole
//   onToggle(on)           the user switched them in the browser's own menu
window.createSubtitles = function (
  video,
  { position, load, onError, onToggle },
) {
  // How close to the end of the loaded stretch the playhead gets before the
  // next window is fetched.
  const AHEAD = 40;
  const RETRY_MS = 10000;

  // One track for the page's whole life: a TextTrack made by addTextTrack can
  // be emptied but never removed.
  let track = null;
  let source = null;
  let cues = [];
  let seen = new Set(); // neighbouring windows repeat the cue between them
  let ranges = [];
  let pending = null; // {t, abort} of the fetch in flight
  let retryAt = 0;

  function clear() {
    if (pending) pending.abort.abort();
    pending = null;
    cues.forEach((c) => track.removeCue(c));
    cues = [];
    seen = new Set();
    ranges = [];
    retryAt = 0;
  }

  function add(c) {
    const key = `${c.start}|${c.end}|${c.text}`;
    if (seen.has(key)) return;
    seen.add(key);
    const cue = new VTTCue(c.start, c.end, c.text);
    track.addCue(cue);
    cues.push(cue);
  }

  // The second to fetch for, or null when what is loaded covers the playhead
  // and enough beyond it.
  function wanted() {
    const t = position() || 0;
    const here = ranges.find((r) => t >= r.start && t < r.end);
    if (!here) return t;
    if (source.file || here.end - t > AHEAD) return null;
    if (isFinite(video.duration) && here.end >= video.duration - 1) return null;
    return ranges.some((r) => here.end >= r.start && here.end < r.end)
      ? null
      : here.end;
  }

  async function update() {
    if (!source || Date.now() < retryAt) return;
    const t = wanted();
    if (t === null) return;
    if (pending) {
      // Still on its way — unless a seek has left it behind.
      if (Math.abs(pending.t - t) < AHEAD) return;
      pending.abort.abort();
    }
    const mine = (pending = { t, abort: new AbortController() });
    try {
      const r = await load(source, t, mine.abort.signal);
      if (pending !== mine) return;
      r.cues.forEach(add);
      // A sidecar is all there is, whatever length the server believes the
      // video to be. An empty window must still move on, or it loops.
      ranges.push(
        source.file
          ? { start: 0, end: Infinity }
          : { start: Math.min(r.start, t), end: Math.max(r.end, t + 1) },
      );
    } catch (e) {
      if (pending !== mine || e.name === "AbortError") return;
      retryAt = Date.now() + RETRY_MS;
      onError(e);
    } finally {
      if (pending === mine) pending = null;
    }
  }

  video.addEventListener("timeupdate", update);
  video.addEventListener("seeking", update);
  video.textTracks.addEventListener("change", () => {
    if (!track) return;
    const on = track.mode === "showing";
    if (on !== !!source) onToggle(on);
  });

  return {
    // source: {track: n} | {file: name} | null for none.
    select(next) {
      if (!track) {
        if (!next) return;
        track = video.addTextTrack("subtitles", "subtitles");
      }
      clear();
      source = next;
      track.mode = source ? "showing" : "disabled";
      update();
    },
  };
};
