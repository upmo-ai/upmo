import { describe, expect, it } from "vitest";

import { usdToMicro } from "../providers/models";
import { budgetProblem } from "./rules";

describe("budgetProblem", () => {
  it.each([
    ["0.01", 10_000],
    ["2.00", 2_000_000],
    ["1000", 1_000_000_000],
  ])("accepts %s as exactly %i micro-USD", (text, micro) => {
    expect(budgetProblem(text)).toBeNull();
    expect(usdToMicro(text)).toBe(micro);
  });

  it.each(["1000.01", "0", "0.001", "1.005", "2.000", "abc"])("refuses %s", (text) => {
    expect(budgetProblem(text)).toBe("Enter an amount from 0.01 to 1000.00 USD.");
  });
});
