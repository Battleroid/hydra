// The rules editor. The kit's CodeArea hook highlights it and numbers the
// lines; the preview panel is htmx (see templates/rules/index.html). Here:
// Ctrl/Cmd+S saves, and leaving with unsaved edits asks first.

const form = document.getElementById("rules-form");
const text = document.getElementById("rules-text");
if (form && text) {
  const saved = text.value;
  let submitting = false;

  text.addEventListener("keydown", (e) => {
    if ((e.ctrlKey || e.metaKey) && e.key.toLowerCase() === "s") {
      e.preventDefault();
      form.requestSubmit();
    }
  });
  form.addEventListener("submit", () => { submitting = true; });
  addEventListener("beforeunload", (e) => {
    if (!submitting && text.value !== saved) e.preventDefault();
  });
}
