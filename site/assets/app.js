"use strict";

const $ = selector => document.querySelector(selector);
const all = selector => [...document.querySelectorAll(selector)];
const icon = name => "./assets/icons.svg?v=20261223a#" + name;
let english = false;
try { english = localStorage.getItem("clivm-lang") === "en"; } catch {}
const t = (zh, en) => english ? en : zh;
const preview = $(".visual");
const labels = all("[data-en]");
for (const node of labels) node.dataset.zh = node.textContent;

function label(button, text) {
  button.setAttribute("aria-label", text);
  button.title = text;
}

const menu = $("#menu");
function toggleMenu(open) {
  menu.setAttribute("aria-expanded", open);
  $("#nav").classList.toggle("open", open);
  $("#menu use").setAttribute("href", icon(open ? "close" : "menu"));
}
menu.onclick = () => toggleMenu(menu.getAttribute("aria-expanded") !== "true");
document.addEventListener("click", event => {
  if (!menu.contains(event.target)) toggleMenu(false);
});
document.addEventListener("keydown", event => {
  if (event.key === "Escape" && $("#nav.open")) {
    toggleMenu(false);
    menu.focus();
  }
});

async function copyText(value) {
  if (navigator.clipboard && navigator.clipboard.writeText) {
    try {
      await navigator.clipboard.writeText(value);
      return true;
    } catch { /* Plain HTTP or denied clipboard access. */ }
  }
  const previous = document.activeElement;
  const field = document.createElement("textarea");
  field.value = value;
  field.readOnly = true;
  field.style.cssText = "position:fixed;top:0;left:0;width:1px;height:1px;opacity:0;font-size:16px";
  document.body.append(field);
  try {
    field.focus({preventScroll: true});
    field.select();
    field.setSelectionRange(0, value.length);
    return document.execCommand("copy");
  } catch {
    return false;
  } finally {
    field.remove();
    previous?.focus({preventScroll: true});
  }
}

let toastTimeout;
function renderCopyMessage(copied) {
  $("#toast").textContent = copied
    ? t("已复制到剪贴板", "Copied to clipboard")
    : t("复制失败，请选中文字后手动复制", "Copy failed. Select the text and copy it manually.");
}
for (const pre of all("pre")) {
  const box = document.createElement("div");
  box.className = "snippet";
  pre.tabIndex = 0;
  const button = document.createElement("button");
  button.className = "copy";
  button.innerHTML = `<svg><use href="${icon("copy")}"/></svg>`;
  pre.replaceWith(box);
  box.append(pre, button);
  button.onclick = async () => {
    const copied = await copyText(pre.textContent);
    const toast = $("#toast");
    toast.dataset.copied = String(copied);
    renderCopyMessage(copied);
    toast.classList.add("show");
    clearTimeout(toastTimeout);
    toastTimeout = setTimeout(() => toast.classList.remove("show"), 1900);
    if (copied) {
      const use = button.querySelector("use");
      use.setAttribute("href", icon("check"));
      setTimeout(() => use.setAttribute("href", icon("copy")), 1600);
    }
  };
}

function select(buttons, index) {
  buttons.forEach((el, i) => el.setAttribute("aria-pressed", i === index));
}

// Pages fills in the slug. A fork's raw installer also needs its release repository.
const repository = "__CLIVM_REPOSITORY__";
const slug = /^[\w.-]+\/[\w.-]+$/.test(repository) ? repository : "lenzhang/clivm";
$(".github").href = "https://github.com/" + slug;
const shell = slug === "lenzhang/clivm" ? "sh" : `CLIVM_REPO=${slug} sh`;
const install = `curl -fsSL https://raw.githubusercontent.com/${slug}/main/site/install.sh | ${shell}`;
if ($("#install-command")) $("#install-command").textContent = install;
const commands = [install, "clivm skill install --all", "mkdir -p bin && go build -o ./bin/ ./cmd/clivm ./cmd/clivmd ./cmd/clivm-relay"];
let tab = 0;
function renderInstall() {
  $("#command").textContent = commands[tab];
  $("#command").parentElement.scrollLeft = 0;
  $("#hint").textContent = [
    t($("#hint").dataset.zh, $("#hint").dataset.en),
    t("为当前用户的五类 Agent 一键安装 CLIVM Skill", "Install the CLIVM skill for all five agents in your home directory"),
    t("在 CLIVM 仓库根目录运行，编译产物输出至 bin 目录", "Run from the CLIVM repository root to build the binaries in bin/")
  ][tab];
}
const tabs = all("#tabs button");
tabs.forEach((button, i) => button.onclick = () => {
  tab = i;
  select(tabs, i);
  renderInstall();
});

function setupPreview() {
  const video = $("#hero-video");
  const steps = [
    [0, "Agent 自动拉起环境并完成应用安装", "Agent boots environment & installs app build"],
    [1.25, "读取控件树，自动点击按钮并填写任务", "Reads UI tree, clicks controls & enters tasks"],
    [7.92, "自动切换深色模式与同步开关", "Toggles Dark Mode & Auto-Sync switches"],
    [9.58, "滚动长列表并定位选中第 12 项", "Scrolls list & selects Item #12"],
    [11.78, "弹窗校验完成，直查沙盒 SQLite 核验落盘 ✓", "Modal checked & sandbox SQLite verified ✓"]
  ];
  const progress = $(".run-progress");
  const tracks = all(".tracks i");
  const reduced = matchMedia("(prefers-reduced-motion: reduce)");
  let userPaused = false;
  let motionBlocked = reduced.matches;
  let activeStep;

  function caption() {
    let step = 0;
    while (step + 1 < steps.length && video.currentTime >= steps[step + 1][0]) step++;
    if (step === activeStep) return;
    activeStep = step;
    $(".step-number").textContent = "0" + (step + 1) + " / 05";
    $(".step-text").textContent = t(steps[step][1], steps[step][2]);
    progress.classList.toggle("verified", step === steps.length - 1);
    tracks.forEach((track, i) => track.classList.toggle("lit", i <= step));
  }
  function controls() {
    preview.classList.toggle("paused", video.paused);
    label($("#pause"), video.paused ? t("播放自动验证演示", "Play demo") : t("暂停自动验证演示", "Pause demo"));
    $("#pause use").setAttribute("href", icon(video.paused ? "play" : "pause"));
  }
  function play() {
    video.play().catch(controls);
  }
  function resume() {
    if (!userPaused && !motionBlocked && !document.hidden && video.paused) play();
  }
  function start() {
    userPaused = motionBlocked = false;
    play();
  }
  $("#pause").onclick = () => {
    if (video.paused) start();
    else {
      userPaused = true;
      video.pause();
    }
  };
  $("#replay").onclick = () => {
    video.currentTime = 0;
    start();
  };
  video.ontimeupdate = caption;
  video.onplay = video.onpause = controls;
  if (motionBlocked) {
    video.autoplay = false;
    video.pause();
  }
  reduced.onchange = () => {
    motionBlocked = reduced.matches;
    if (motionBlocked) video.pause();
    else resume();
  };
  // WebKit can pause inline playback when the other recording starts.
  if ("IntersectionObserver" in window) {
    new IntersectionObserver(([entry]) => {
      if (entry.isIntersecting) resume();
      else video.pause();
    }, {threshold: [0, 0.5, 1]}).observe(video);
  }
  document.addEventListener("visibilitychange", () => {
    const rect = video.getBoundingClientRect();
    if (rect.bottom > 0 && rect.top < innerHeight) resume();
  });
  return () => {
    activeStep = null;
    video.setAttribute("aria-label", t("macOS 与 Android 同步验证演示", "Synchronized verification on macOS and Android"));
    label($("#replay"), t("重播自动验证演示", "Replay demo"));
    controls();
    caption();
  };
}
const updatePreview = preview && setupPreview();

const demos = [
  // Chapter times in seconds on the original clip, scaled to the loaded duration.
  {file: "android-emulator", width: 720, height: 1440, duration: 19.4, starts: [0,1.1,3.5,6.15,7.92,10.3,17.45,18.59,19]},
  {file: "ios", width: 430, height: 932, duration: 12.467, starts: [0,1,2.95,5,7.12,8.24,9.85,11.06,11.85]},
  {file: "macos-appkit", width: 1280, height: 800, duration: 14, starts: [0,1.25,3.6,5.85,7.92,9.58,11.78,13.05,13.6]},
  {file: "windows", width: 1024, height: 768, duration: 16, starts: [0, 0.65, 2.55, 5.55, 7.95, 9.8, 11.9, 13.85, 14.95]},
  {file: "harmonyos", width: 432, height: 864, duration: 15.7, starts: [0, 1.1, 2.75, 6, 9.25, 11, 13.3, 14.45, 15.55]}
];
const player = $("#demos video");
const frames = $("#demos details");
const picker = all("#picker button");
const chapters = all("#chapters button");
let current = 0;
let blobURL, loadingBlob, pendingChapter;
const asset = suffix => "./assets/demos/" + demos[current].file + suffix + "?v=20261223a";
function playbackState() {
  const button = $("#demo-play");
  label(button, player.paused ? t("播放录屏", "Play recording") : t("暂停录屏", "Pause recording"));
  button.querySelector("use").setAttribute("href", icon(player.paused ? "play" : "pause"));
}
function demoLabel() {
  const {width, height, duration} = demos[current];
  const name = picker[current].textContent.trim();
  const title = name + [
    t(" 模拟器", " emulator"), "", t(" 桌面环境", " desktop"),
    t(" 11 桌面环境", " 11 desktop"), t(" 手机环境", " phone")
  ][current];
  const detail = t("自动交互与 SQLite 校验", "UI automation and SQLite checks");
  $("#demo-title").textContent = title;
  playbackState();
  label($("#seek"), t("录屏进度", "Recording position"));
  label($("#expand"), t("全屏播放", "Full screen"));
  $("#details").textContent = detail + " · " + width + "×" + height + " · " + duration.toFixed(1) + t(" 秒", " s");
  player.setAttribute("aria-label", t(title + " · Verify Lab 操作录屏", "Verify Lab demo on " + title));
  $(".strip img").alt = t(title + " · Verify Lab 关键帧（添加任务至关闭详情弹窗，共 8 帧）", "Eight frames from Verify Lab on " + title + ", from adding tasks to closing the inspector");
}
function showStrip() {
  if (!frames.open) return;
  const original = asset("-strip.png");
  $(".strip img").src = [0, 3, 4].includes(current) ? asset("-eight-strip.png") : original;
  $("#original").href = original;
  $(".strip").scrollLeft = 0;
}
function chapterTime(i) {
  const {duration, starts} = demos[current];
  return starts[i] * (player.duration || duration) / duration;
}
function highlight() {
  $("#seek").value = player.currentTime;
  const seconds = Math.floor(player.currentTime);
  $("#elapsed").textContent = "0:" + String(seconds).padStart(2, "0");
  let active = 0;
  while (active + 1 < chapters.length && player.currentTime + 0.005 >= chapterTime(active + 1)) active++;
  if (chapters[active].getAttribute("aria-pressed") !== "true") select(chapters, active);
}
// Some LAN servers ignore Range requests. A fully buffered MP4 can still have
// a zero-length seekable range. Use a local Blob only for those servers.
async function enableSeeking() {
  if (blobURL || loadingBlob) return;
  if (!player.error && player.seekable.length && player.seekable.end(0) > 0) return;
  const request = new AbortController();
  loadingBlob = request;
  try {
    const response = await fetch(asset("-verify.mp4"), {signal: request.signal});
    if (!response.ok) return;
    const file = await response.blob();
    if (request.signal.aborted) return;
    const resume = !player.paused || !!player.error;
    const time = player.currentTime;
    blobURL = URL.createObjectURL(file);
    player.src = blobURL;
    if (time) player.currentTime = time;
    if (resume) player.play().catch(() => {});
    else player.pause();
  } catch {
    // Keep the original media if the fetch fails.
  } finally {
    if (loadingBlob === request) loadingBlob = null;
  }
}
if (player) {
  // Keep the Dock visible even when playback is paused or scrubbing.
  player.controls = false;
  $(".playback").hidden = false;
  player.onplay = player.onpause = playbackState;
  $("#demo-play").onclick = player.onclick = () => {
    if (player.paused) player.play().catch(playbackState);
    else player.pause();
  };
  $("#seek").oninput = event => { player.currentTime = event.target.valueAsNumber; };
  $("#expand").hidden = !document.fullscreenEnabled && !player.webkitEnterFullscreen;
  $("#expand").onclick = () => {
    if (document.fullscreenEnabled) {
      player.controls = true;
      player.requestFullscreen().catch(() => { player.controls = false; });
    } else player.webkitEnterFullscreen();
  };
  player.onfullscreenchange = () => { player.controls = document.fullscreenElement === player; };
  // Leave bandwidth for the first screen. A direct link to #demos loads immediately.
  if ("IntersectionObserver" in window) {
    const observer = new IntersectionObserver(entries => {
      if (!entries.some(entry => entry.isIntersecting)) return;
      observer.disconnect();
      if (current === 0 && !player.hasAttribute("src")) player.src = player.dataset.src;
    }, {rootMargin: "200px"});
    observer.observe(player);
  } else {
    player.src = player.dataset.src;
  }
  player.oncanplay = enableSeeking;
  player.onerror = enableSeeking;
  player.onloadedmetadata = () => {
    $("#seek").max = player.duration;
    $("#seek").disabled = false;
    if (pendingChapter != null) {
      player.currentTime = chapterTime(pendingChapter);
      pendingChapter = null;
    }
  };
  frames.ontoggle = showStrip;
  picker.forEach((button, i) => button.onclick = () => {
    if (i === current) return;
    player.pause();
    loadingBlob?.abort();
    loadingBlob = null;
    if (blobURL) URL.revokeObjectURL(blobURL);
    blobURL = null;
    pendingChapter = null;
    current = i;
    const {width, height} = demos[i];
    select(picker, i);
    $("#seek").disabled = true;
    $(".device").classList.toggle("landscape", width > height);
    player.width = width;
    player.height = height;
    player.style.aspectRatio = width > height ? width + " / " + height : "";
    player.poster = asset("-poster.png");
    player.src = asset("-verify.mp4");
    player.muted = true;
    player.play().catch(playbackState);
    select(chapters, 0);
    demoLabel();
    showStrip();
  });
  chapters.forEach((button, i) => button.onclick = () => {
    if (i === chapters.length - 1) player.pause();
    if (player.readyState && !loadingBlob) player.currentTime = chapterTime(i);
    else pendingChapter = i;
    select(chapters, i);
    if (player.getBoundingClientRect().bottom < innerHeight * 0.4) {
      player.scrollIntoView({block: "center"});
    }
  });
  player.ontimeupdate = highlight;
  highlight();
}

const toc = $("#toc");
if (toc) {
  const links = all(".sidebar a");
  toc.onchange = () => { location.hash = toc.value; };
  function syncSection() {
    const visible = links.filter(link => $(link.hash).getBoundingClientRect().top <= 175);
    const active = visible[visible.length - 1] || links[0];
    links.forEach(link => link.toggleAttribute("data-active", link === active));
    toc.value = active.hash;
  }
  window.addEventListener("scroll", syncSection, {passive: true});
  syncSection();
}
function translate() {
  document.documentElement.lang = t("zh-Hans", "en");
  labels.forEach(node => {
    const text = t(node.dataset.zh, node.dataset.en);
    if (node.textContent !== text) node.textContent = text;
  });
  label($("#language"), t("切换到英文", "Switch to Chinese"));
  label(menu, t("导航菜单", "Navigation menu"));
  all(".copy").forEach(button => label(button, t("复制代码", "Copy code")));
  if ($("#toast").hasAttribute("data-copied")) renderCopyMessage($("#toast").dataset.copied === "true");
  if (updatePreview) updatePreview();
  if (player) {
    demoLabel();
    renderInstall();
  } else if (toc) label(toc, t("跳转至文档章节", "Jump to a section"));
}
$("#language").onclick = () => {
  // Keep the reader's place when translated paragraphs change height.
  const top = toc && innerWidth < 850 ? 140 : 90;
  const anchor = scrollY > 0 && all("main section, main h3, main p, main li, .snippet, #picker, .stage, .steps, .platform-grid article")
    .reverse().find(node => node.getBoundingClientRect().top <= top && node.offsetHeight);
  const before = anchor && anchor.getBoundingClientRect().top;
  english = !english;
  try { localStorage.setItem("clivm-lang", t("zh", "en")); } catch {}
  translate();
  if (anchor) scrollBy(0, anchor.getBoundingClientRect().top - before);
};
translate();
