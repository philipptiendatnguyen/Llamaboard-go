// Dictation. The button exists only when a model for it is set, because most model servers cannot transcribe.
import { $, raw, toast, guard, on, later } from './core.js';
import { pref } from './prefs.js';

let recorder = null;

export function initVoice(use) {
  const button = $('voice'), show = () => { button.hidden = !pref('voice') || !navigator.mediaDevices; };
  const mark = is => button.setAttribute('aria-pressed', String(is));
  const stopLater = later(() => recorder?.stop(), 120_000); // nobody dictates longer in one go
  button.onclick = guard(async () => {
    if (recorder) return recorder.stop();
    const sound = await navigator.mediaDevices.getUserMedia({ audio: true }), parts = [];
    recorder = new MediaRecorder(sound);
    recorder.ondataavailable = e => parts.push(e.data);
    recorder.onstop = guard(async () => {
      for (const t of sound.getTracks()) t.stop();
      const kind = recorder.mimeType, form = new FormData();
      recorder = null;
      mark(false);
      form.append('model', pref('voice'));
      form.append('file', new Blob(parts, { type: kind }), 'voice.' + (/mp4/.test(kind) ? 'mp4' : 'webm'));
      const { text } = await (await raw('/llm/v1/audio/transcriptions', { method: 'POST', body: form })).json();
      if (text?.trim()) use(text.trim()); else toast('Nothing was understood');
    });
    recorder.start();
    mark(true);
    stopLater();
  });
  on('prefs', key => { if (key === 'voice') show(); });
  on('server', show);
}
