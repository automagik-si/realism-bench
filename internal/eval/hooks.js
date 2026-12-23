// Runs in every new page and frame before any script of the submission. It reports calls of forbidden APIs
// and lost graphics contexts to the evaluator at once, because a page that blocks its thread afterwards
// answers no question any more.
//
// The submission must not be able to silence it. So nothing here is on window, the original functions stay
// private, and everything that runs later uses only names that this function took before the submission
// ran: a script can replace every builtin, and every method of every prototype. An argument that decides is
// read once, and the same value goes to the original. A report that throws keeps the original from running.
//
// Builtins read properties too, which a script can also change. So what runs later has no instanceof, no
// iterator (no for-of, no spread, no list pattern), no promise that looks up its constructor (see whenDone),
// no object that a promise could take for another promise (see noThen), and no descriptor or options object
// with a prototype. It reads an argument by its number only where a number that is missing changes nothing.
(() => {
  'use strict';
  const send = window.__rbReport;
  delete window.__rbReport;
  if (typeof send !== 'function') return; // the evaluator fails a page that never reports "ready"
  send('ready');

  const { apply, construct, defineProperty, deleteProperty, getOwnPropertyDescriptor } = Reflect;
  const { isView } = ArrayBuffer;
  const { toLowerCase, slice } = String.prototype;
  const { then } = Promise.prototype;
  const { addEventListener } = EventTarget.prototype;
  const text = (value) => `${value}`;
  const cut = (value, length) => apply(slice, text(value), [0, length]);
  const lower = (value) => apply(toLowerCase, value, []);

  const sent = { __proto__: null };
  let hits = 0;
  let losses = 0;
  const record = (name) => {
    if (sent[name] || hits >= 64) return;
    send('hit ' + name);
    sent[name] = true; // only now: near the end of the stack, send throws
    hits++;
  };
  const recordLoss = (name) => {
    if (losses >= 16) return;
    send('lost ' + name);
    losses++;
  };
  let cards = 0;
  const recordCard = (kind, name) => {
    const report = kind + ' ' + cut(name, 256);
    if (!name || sent[report] || cards >= 16) return;
    send(report);
    sent[report] = true;
    cards++;
  };

  // hook calls before(args, self) and then the original. The handlers have no prototype, because a trap on
  // Object.prototype would be handed the original.
  const hook = (owner, name, before) => {
    const found = owner && getOwnPropertyDescriptor(owner, name);
    if (!found || typeof found.value !== 'function') return;
    found.value = new Proxy(found.value, {
      __proto__: null,
      apply(original, self, args) {
        before(args, self);
        return apply(original, self, args);
      },
    });
    defineProperty(owner, name, found);
  };
  const hookSetter = (owner, name, before) => {
    const found = owner && getOwnPropertyDescriptor(owner, name);
    if (!found || !found.set) return;
    found.set = new Proxy(found.set, {
      __proto__: null,
      apply(original, self, args) {
        before(args, self);
        return apply(original, self, args);
      },
    });
    defineProperty(owner, name, found);
  };
  const hookClass = (owner, name, tag) => {
    const Original = owner && owner[name];
    if (typeof Original !== 'function') return;
    const Hooked = new Proxy(Original, {
      __proto__: null,
      construct(original, args, target) {
        record(tag);
        return construct(original, args, target === Hooked ? original : target);
      },
    });
    defineProperty(owner, name, { value: Hooked, writable: true, configurable: true, enumerable: false });
    defineProperty(Original.prototype, 'constructor', { value: Hooked, writable: true, configurable: true, enumerable: false });
  };
  const always = (tag) => () => record(tag);
  const proto = (name) => window[name] && window[name].prototype;
  const getter = (name, property) => {
    const found = proto(name) && getOwnPropertyDescriptor(proto(name), property);
    return found && found.get;
  };

  // Whether a value is an image is asked of the getter of its class, which refuses every other object.
  const media = [
    getter('HTMLImageElement', 'naturalWidth'),
    getter('HTMLVideoElement', 'videoWidth'),
    getter('ImageBitmap', 'width'),
    getter('SVGImageElement', 'href'),
  ];
  const is = (read, value) => {
    if (!read) return false;
    try {
      apply(read, value, []);
      return true;
    } catch {
      return false;
    }
  };
  const isMedia = (value) => {
    if (typeof value !== 'object' || value === null || isView(value)) return false;
    for (let i = 0; i < 4; i++) {
      if (is(media[i], value)) return true;
    }
    return false;
  };

  // 1. Images, video and audio
  for (const name of ['src', 'srcset']) {
    hookSetter(proto('HTMLImageElement'), name, (args) => {
      if (args[0]) record('HTMLImageElement.' + name);
    });
  }
  hook(Element.prototype, 'setAttribute', (args, self) => {
    if (args.length < 2 || !is(media[0], self)) return;
    const name = lower(args[0] = text(args[0]));
    if ((name === 'src' || name === 'srcset') && args[1]) record('HTMLImageElement.setAttribute.' + name);
  });
  hookSetter(proto('HTMLMediaElement'), 'src', (args) => {
    if (args[0]) record('HTMLMediaElement.src');
  });
  hook(proto('HTMLMediaElement'), 'load', always('HTMLMediaElement.load'));
  hook(window, 'createImageBitmap', always('createImageBitmap'));
  for (const name of ['ImageDecoder', 'VideoDecoder', 'AudioDecoder']) hookClass(window, name, name);
  hook(proto('BaseAudioContext'), 'decodeAudioData', always('decodeAudioData'));

  // 2. Images as textures
  for (const context of ['WebGLRenderingContext', 'WebGL2RenderingContext']) {
    for (const name of ['texImage2D', 'texSubImage2D', 'texImage3D', 'texSubImage3D']) {
      hook(proto(context), name, (args) => {
        for (let i = 0; i < args.length; i++) {
          if (isMedia(args[i])) record('webgl.' + name + '.media');
        }
      });
    }
  }
  hook(proto('GPUQueue'), 'copyExternalImageToTexture', (args) => {
    const from = args[0];
    if (typeof from !== 'object' || from === null) return;
    const { source, origin, flipY } = from;
    if (isMedia(source)) record('webgpu.copyExternalImageToTexture.media');
    args[0] = { __proto__: null, source, origin, flipY };
  });

  // 3. Text and fonts
  for (const context of ['CanvasRenderingContext2D', 'OffscreenCanvasRenderingContext2D']) {
    for (const name of ['fillText', 'strokeText']) hook(proto(context), name, always('Canvas2D.' + name));
  }
  hookClass(window, 'FontFace', 'FontFace');

  // 4. The network, compiled code, and places where these hooks do not run. The evaluator itself sees frames
  // and windows, however they are made.
  hook(window, 'fetch', (args) => {
    const input = args[0];
    record('fetch:' + cut(typeof input === 'object' && input !== null && input.url || (typeof input === 'string' ? input : ''), 64));
  });
  hook(proto('XMLHttpRequest'), 'open', (args) => record('XMLHttpRequest:' + cut(args[1] || '', 64)));
  for (const name of ['WebSocket', 'EventSource', 'DecompressionStream', 'Worker', 'SharedWorker']) hookClass(window, name, name);
  hook(proto('ServiceWorkerContainer'), 'register', always('serviceWorker.register'));
  hook(proto('Worklet'), 'addModule', always('Worklet.addModule'));
  if (window.WebAssembly) {
    for (const name of ['instantiate', 'instantiateStreaming', 'compile', 'compileStreaming']) hook(WebAssembly, name, always('WebAssembly.' + name));
    for (const name of ['Module', 'Instance']) hookClass(WebAssembly, name, 'WebAssembly.' + name);
  }
  hook(Document.prototype, 'createElement', (args) => {
    if (args.length > 0 && lower(args[0] = text(args[0])) === 'iframe') record('iframe');
  });

  // 5. Lost contexts, and the name of the graphics card
  const onLoss = () => recordLoss('webglcontextlost');
  apply(addEventListener, window, ['webglcontextlost', onLoss, true]);
  // Listeners of the page can come first if the canvas is not in the document. So who stops the event reports it.
  const eventType = getter('Event', 'type');
  const beforeStop = (args, self) => {
    if (is(eventType, self) && apply(eventType, self, []) === 'webglcontextlost') onLoss();
  };
  hook(Event.prototype, 'stopPropagation', beforeStop);
  hook(Event.prototype, 'stopImmediatePropagation', beforeStop);
  hookSetter(Event.prototype, 'cancelBubble', beforeStop);

  const contexts = {
    __proto__: null,
    webgl: proto('WebGLRenderingContext'),
    'experimental-webgl': proto('WebGLRenderingContext'),
    webgl2: proto('WebGL2RenderingContext'),
  };
  for (const kind in contexts) contexts[kind] = contexts[kind] && { __proto__: null, getExtension: contexts[kind].getExtension, getParameter: contexts[kind].getParameter };
  for (const canvas of [proto('HTMLCanvasElement'), proto('OffscreenCanvas')]) {
    const getContext = canvas && getOwnPropertyDescriptor(canvas, 'getContext');
    if (!getContext) continue;
    getContext.value = new Proxy(getContext.value, {
      __proto__: null,
      apply(original, self, args) {
        if (args.length > 0) args[0] = text(args[0]);
        const context = apply(original, self, args);
        const calls = args.length > 0 && contexts[args[0]];
        if (context && calls) {
          apply(addEventListener, self, ['webglcontextlost', onLoss]);
          const debug = apply(calls.getExtension, context, ['WEBGL_debug_renderer_info']);
          recordCard('gl', apply(calls.getParameter, context, [debug ? 0x9246 /* UNMASKED_RENDERER_WEBGL */ : 0x1f01 /* RENDERER */]) || '');
        }
        return context;
      },
    });
    defineProperty(canvas, 'getContext', getContext);
  }

  // whenDone calls use with the result of a promise that Chrome made, before the page can get it. then() asks
  // the promise for its constructor, and that one for the class of the promise that then() returns. Both can
  // belong to the page. With an own constructor that is undefined, then() asks nobody.
  const noConstructor = { __proto__: null, value: undefined, configurable: true };
  const whenDone = (promise, use) => {
    if (!defineProperty(promise, 'constructor', noConstructor)) throw 'no report is possible';
    apply(then, promise, [use, () => {}]);
    deleteProperty(promise, 'constructor');
  };
  // A promise that gets an object with a then() calls it, and the page could put it on the class of the
  // object, or on Object.prototype, and hand over something else. So these classes have an own then for good.
  for (const name of ['GPUAdapter', 'GPUDevice', 'GPUDeviceLostInfo']) {
    if (proto(name)) defineProperty(proto(name), 'then', { value: undefined, writable: false, configurable: false, enumerable: false });
  }
  const after = (owner, name, use) => {
    const found = owner && getOwnPropertyDescriptor(owner, name);
    if (!found || typeof found.value !== 'function') return;
    found.value = new Proxy(found.value, {
      __proto__: null,
      apply(original, self, args) {
        const promise = apply(original, self, args);
        whenDone(promise, use); // if this throws, the page does not get the promise either
        return promise;
      },
    });
    defineProperty(owner, name, found);
  };
  const adapterInfo = getter('GPUAdapter', 'info');
  const infoParts = [];
  for (const name of ['vendor', 'architecture', 'description', 'device']) infoParts[infoParts.length] = getter('GPUAdapterInfo', name);
  after(proto('GPU'), 'requestAdapter', (adapter) => {
    if (!adapter || !adapterInfo) return;
    const info = apply(adapterInfo, adapter, []);
    let label = '';
    for (let i = 0; i < 4; i++) {
      const part = infoParts[i] && apply(infoParts[i], info, []);
      if (part) label += (label && ' ') + part;
    }
    recordCard('gpu', label);
  });
  const deviceLost = getter('GPUDevice', 'lost');
  const lostMessage = getter('GPUDeviceLostInfo', 'message');
  after(proto('GPUAdapter'), 'requestDevice', (device) => {
    if (!device || !deviceLost) return;
    whenDone(apply(deviceLost, device, []), (info) => recordLoss('webgpu.device.lost:' + cut(lostMessage ? apply(lostMessage, info, []) : '', 200)));
  });

  // 6. The frame rate. The evaluator starts and ends the samples with an event from a JavaScript world of its
  // own, which no script of the page can reach. The name of the event is random, and nobody else sees it.
  // A sample is the time since the frame before, the time of the scene, and the time of Chrome, which it
  // passes to the callback of the frame. The page can say that the playback is over, but the samples go on for
  // its whole length. If the page stops them, the evaluator sees that the end is missing.
  const { now } = Performance.prototype;
  const { performance, requestAnimationFrame, Number, Float64Array } = window;
  const { stopImmediatePropagation } = Event.prototype;
  const eventDetail = getter('CustomEvent', 'detail');
  const clock = () => apply(now, performance, []);
  const maxFrames = 100000;
  let samples = null;
  let frames = 0;
  let played = 0; // frames until the page said for the first time that the playback is over
  let over = false;
  const startSamples = (durationS) => {
    const api = window.realismBench || window.lmark;
    samples = new Float64Array(maxFrames * 3);
    api.setMode('rail');
    api.play(0);
    let previous = clock();
    const endsAt = previous + durationS * 1000;
    const tick = (time) => {
      const info = api.info() || {};
      const timeS = Number(info.timeS);
      const { playing } = info;
      if (frames < maxFrames) {
        samples[frames * 3] = time - previous;
        samples[frames * 3 + 1] = timeS;
        samples[frames * 3 + 2] = time;
        frames++;
      }
      previous = time;
      const more = typeof playing === 'boolean' ? playing : timeS < durationS - 0.02;
      if (!over) played = frames;
      if (!more) over = true;
      // A scene that never stops is not recorded forever.
      if (time < endsAt || (more && time < endsAt + 8500)) apply(requestAnimationFrame, window, [tick]);
    };
    apply(requestAnimationFrame, window, [tick]);
  };
  const sendSamples = () => {
    for (let i = 0; i < frames * 3;) {
      let part = 'frames';
      for (let n = 0; n < 600 && i < frames * 3; n++, i++) part += ' ' + samples[i];
      send(part);
    }
    send('framesend ' + frames + ' ' + played);
  };
  apply(addEventListener, window, ['SAMPLER_EVENT', (event) => {
    apply(stopImmediatePropagation, event, []);
    if (samples) return sendSamples();
    try {
      startSamples(apply(eventDetail, event, []));
    } catch (error) { // not a page error: only this measurement fails
      let message = 'an exception';
      try { message = cut(error, 200); } catch {}
      send('framesfailed ' + message);
    }
  }, true]);
})();
