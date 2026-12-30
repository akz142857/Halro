import { fireEvent, render, screen } from "@testing-library/react";
import { useState } from "react";
import { expect, it, vi } from "vitest";
import { applyLocale } from "./i18n";
import { DateField } from "./DateField";

it("displays calendar dates in the console language and preserves ISO values", async () => {
  function Example() {
    const [value, setValue] = useState("");
    return <DateField label="Date" value={value} onChange={setValue} max="2028-02-29" />;
  }
  const { container } = render(<Example />);
  const input = screen.getByLabelText("Date");
  const picker = container.querySelector('input[type="date"]') as HTMLInputElement;
  expect(input).toHaveAttribute("placeholder", "年/月/日");
  fireEvent.change(input, { target: { value: "2028/02/29" } });
  expect(picker.value).toBe("2028-02-29");
  await applyLocale("en-US");
  expect(await screen.findByDisplayValue("02/29/2028")).toBe(input);
  fireEvent.change(input, { target: { value: "03/01/2028" } });
  fireEvent.blur(input);
  expect(screen.getByRole("alert")).toHaveTextContent(/start date/);
  expect(picker.value).toBe("2028-02-29");
  fireEvent.change(input, { target: { value: "02/29/2027" } });
  expect(input).toBeInvalid();
  fireEvent.keyDown(input, { key: "Escape" });
  expect(input).toHaveValue("02/29/2028");
  fireEvent.change(picker, { target: { value: "2027-03-04" } });
  expect(input).toHaveValue("03/04/2027");
  fireEvent.change(input, { target: { value: "" } });
  expect(picker.value).toBe("");
});

it("accepts a pending date when the other end of the range is corrected", async () => {
  await applyLocale("zh-CN");
  function Range() {
    const [start, setStart] = useState("2026-01-01");
    const [end, setEnd] = useState("2026-01-31");
    return <>
      <DateField label="Start" value={start} max={end} onChange={setStart} />
      <DateField label="End" value={end} min={start} onChange={setEnd} />
      <output>{start}..{end}</output>
    </>;
  }
  render(<Range />);
  const start = screen.getByLabelText("Start");
  fireEvent.change(start, { target: { value: "2026/02/01" } });
  fireEvent.blur(start);
  expect(start).toBeInvalid();
  fireEvent.change(screen.getByLabelText("End"), { target: { value: "2026/02/28" } });
  expect(start).toBeValid();
  expect(screen.getByRole("status")).toHaveTextContent("2026-02-01..2026-02-28");
});

it("passes wall time to the caller without interpreting it in the browser zone", async () => {
  await applyLocale("en-US");
  const change = vi.fn();
  render(<DateField time required label="Start" value="" onChange={change} />);
  const input = screen.getByLabelText("Start");
  fireEvent.change(input, { target: { value: "11/01/2026 24:00" } });
  expect(input).toBeInvalid();
  expect(change).not.toHaveBeenCalled();
  fireEvent.change(input, { target: { value: "11/01/2026 01:30" } });
  expect(change).toHaveBeenCalledWith("2026-11-01T01:30");
});
