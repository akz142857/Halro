import type { KeyboardEvent as ReactKeyboardEvent } from "react";

// Some IMEs end composition before dispatching the final keydown.
export function isComposing(event: KeyboardEvent) {
  return event.isComposing || event.keyCode === 229;
}

// Horizontal tabs share wrapping and Home/End. Only radio groups also
// consume vertical arrows. Leave modified keys to the browser.
export function moveSelection(event: ReactKeyboardEvent, current: number, count: number, vertical = false) {
  if (!count || event.defaultPrevented || event.altKey || event.ctrlKey || event.metaKey || event.shiftKey || isComposing(event.nativeEvent)) return -1;
  let next: number;
  if (event.key === "ArrowRight" || (vertical && event.key === "ArrowDown")) next = (current + 1) % count;
  else if (event.key === "ArrowLeft" || (vertical && event.key === "ArrowUp")) next = (current + count - 1) % count;
  else if (event.key === "Home") next = 0;
  else if (event.key === "End") next = count - 1;
  else return -1;
  event.preventDefault();
  return next;
}
