// Runs after wasm_exec.js, in a worker made from text the page already holds, so it still starts when offline.
onmessage = async ({ data }) => {
  try {
    if (data.module) {
      const go = new Go();
      const instance = await WebAssembly.instantiate(data.module, go.importObject);
      go.run(instance).finally(() => postMessage({ crashed: true }));
      postMessage({ ready: true });
    } else {
      postMessage({ result: JSON.parse(safebridgeInspect(data.name, new Uint8Array(data.bytes))) });
    }
  } catch {
    postMessage({ crashed: true }); // for example, a file nested too deeply for the browser's stack
  }
};
