/* The chat's microphone: record, turn the recording into 16 kHz mono WAV in
   the browser (so the server needs no ffmpeg, and every browser's own format
   works: Chrome's and Firefox's WebM, Safari's MP4), and hand it to the page,
   which sends it to /api/transcribe.

   Live recording needs a secure page (HTTPS or localhost). A phone that opens
   AI Hub at http://<ip>:8080 can't record live, so the page offers the
   phone's own recorder through a file picker instead, and that file goes
   through toWav the same way. */
'use strict';
(function () {
  const RATE = 16000;

  /* wav packs mono samples (-1..1) as 16-bit PCM WAV. */
  function wav(samples, rate) {
    const n = samples.length, buf = new ArrayBuffer(44 + n * 2), d = new DataView(buf);
    const str = (o, s) => { for (let i = 0; i < s.length; i++) d.setUint8(o + i, s.charCodeAt(i)); };
    str(0, 'RIFF'); d.setUint32(4, 36 + n * 2, true); str(8, 'WAVE');
    str(12, 'fmt '); d.setUint32(16, 16, true); d.setUint16(20, 1, true); d.setUint16(22, 1, true);
    d.setUint32(24, rate, true); d.setUint32(28, rate * 2, true); d.setUint16(32, 2, true); d.setUint16(34, 16, true);
    str(36, 'data'); d.setUint32(40, n * 2, true);
    for (let i = 0; i < n; i++) {
      const s = Math.max(-1, Math.min(1, samples[i]));
      d.setInt16(44 + i * 2, s < 0 ? s * 0x8000 : s * 0x7fff, true);
    }
    return new Blob([buf], { type: 'audio/wav' });
  }

  /* toWav decodes any recording the browser can play and resamples it to
     16 kHz mono (an OfflineAudioContext with one channel mixes stereo down). */
  async function toWav(blob) {
    const AC = window.AudioContext || window.webkitAudioContext;
    const OAC = window.OfflineAudioContext || window.webkitOfflineAudioContext;
    if (!AC || !OAC) throw new Error("This browser can't read recordings");
    const ac = new AC();
    try {
      const buf = await ac.decodeAudioData(await blob.arrayBuffer());
      const off = new OAC(1, Math.max(1, Math.ceil(buf.duration * RATE)), RATE);
      const src = off.createBufferSource();
      src.buffer = buf; src.connect(off.destination); src.start();
      const out = await off.startRendering();
      return wav(out.getChannelData(0), RATE);
    } finally { ac.close().catch(() => {}); }
  }

  /* canRecordLive: this page may ask for the microphone. */
  const canRecordLive = () => !!(window.isSecureContext && navigator.mediaDevices && navigator.mediaDevices.getUserMedia && window.MediaRecorder);

  /* record starts the microphone. It resolves (once the browser allows it)
     to { stop, cancel, done }: done resolves to the recording, or null when
     cancelled. */
  async function record() {
    const stream = await navigator.mediaDevices.getUserMedia({ audio: { channelCount: 1, echoCancellation: true, noiseSuppression: true } });
    const rec = new MediaRecorder(stream), chunks = [];
    let cancelled = false;
    const done = new Promise((resolve, reject) => {
      rec.ondataavailable = e => { if (e.data && e.data.size) chunks.push(e.data); };
      rec.onerror = e => { stream.getTracks().forEach(t => t.stop()); reject(e.error || new Error('The recording failed')); };
      rec.onstop = () => {
        stream.getTracks().forEach(t => t.stop());
        resolve(cancelled || !chunks.length ? null : new Blob(chunks, { type: rec.mimeType || chunks[0].type }));
      };
    });
    rec.start();
    const end = () => { if (rec.state !== 'inactive') rec.stop(); };
    return { stop: end, cancel: () => { cancelled = true; end(); }, done };
  }

  /* micError says, in plain words, why the microphone didn't start. */
  function micError(e) {
    switch (e && e.name) {
      case 'NotAllowedError': case 'SecurityError': return "AI Hub may not use the microphone. Allow it in the browser's settings for this page.";
      case 'NotFoundError': case 'OverconstrainedError': return 'No microphone was found.';
      case 'NotReadableError': return 'Another app is using the microphone.';
    }
    return (e && e.message) || "The microphone didn't start";
  }

  window.AIHubVoice = { RATE, wav, toWav, canRecordLive, record, micError };
})();
