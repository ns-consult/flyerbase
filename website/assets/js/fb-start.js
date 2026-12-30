// The Copy button of /start/. Without a clipboard (an http preview, an old
// browser) it selects the prompt, so that a key press copies it.
const button = document.getElementById("start-copy");
const prompt = document.getElementById("start-prompt");
const say = (text) => {
  button.querySelector("span").textContent = text;
  document.getElementById("start-said").textContent = text;
};
button.hidden = false;
button.addEventListener("click", async () => {
  try {
    await navigator.clipboard.writeText(prompt.textContent);
    say("Copied. Paste it into your coding tool");
  } catch {
    getSelection().selectAllChildren(prompt);
    say("Selected. Press Ctrl+C or ⌘C");
  }
});
