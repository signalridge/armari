// Run with agent-browser eval --stdin against the local Vite development build.
(async () => {
  const library = document.querySelector("#app").__vue_app__.config.globalProperties.$pinia._s.get("library");
  // The 10k fixture includes soft-deleted papers. Include every row for this run.
  for (const paper of library.papers) paper.deletedAt = null;
  const frame = () => new Promise(requestAnimationFrame);
  await frame();
  await frame();
  const list = document.querySelector('main [role="listbox"]');
  if (!list || library.searchHits.length !== 10000 || document.visibilityState !== "visible") {
    throw new Error("Expected a visible 10,000-row list");
  }
  const runs = [];
  for (const startFraction of [0, 0.45, 0.90]) {
    list.scrollTop = Math.floor(startFraction * (list.scrollHeight - list.clientHeight));
    for (let i = 0; i < 15; i++) await frame();
    const start = list.scrollTop;
    const intervals = [];
    let prev = await frame();
    for (let i = 0; i < 300; i++) {
      list.scrollTop += 160;
      const timestamp = await frame();
      intervals.push(Math.round((timestamp - prev) * 1000) / 1000);
      prev = timestamp;
    }
    intervals.sort((a, b) => a - b);
    const quantile = (q) => intervals[Math.ceil(q * intervals.length) - 1];
    if (list.scrollTop <= start) throw new Error("Scroll position did not advance");
    runs.push({
      start, end: list.scrollTop, frames: intervals.length,
      p50: quantile(0.5), p95: quantile(0.95), max: intervals.at(-1),
      within16_7: intervals.filter((ms) => ms <= 16.7).length,
      lastRendered: Number([...list.querySelectorAll("[data-index]")].at(-1)?.dataset.index),
    });
  }
  return { rows: library.searchHits.length, viewport: [innerWidth, innerHeight], runs };
})()
