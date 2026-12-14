import { describe, expect, it } from "vitest";
import type { RuleGroupType } from "react-querybuilder";

import { convertRuleGroupToCEL } from "./celConverterRouting";

// Wraps one condition on the request's records in a rule group.
const entityRule = (operator: string, value: unknown): RuleGroupType => ({
	combinator: "and",
	rules: [{ field: "entities", operator, value }],
});

describe("routing entity conditions", () => {
	it("tests membership in the entities list", () => {
		expect(convertRuleGroupToCEL(entityRule("=", "region:emea"))).toBe('"region:emea" in entities');
		expect(convertRuleGroupToCEL(entityRule("!=", "region:emea"))).toBe('!("region:emea" in entities)');
		expect(convertRuleGroupToCEL(entityRule("in", '["region:emea","team:t1"]'))).toBe(
			'entities.exists(e, e in ["region:emea", "team:t1"])',
		);
		expect(convertRuleGroupToCEL(entityRule("notIn", '["region:emea"]'))).toBe('!entities.exists(e, e in ["region:emea"])');
		expect(convertRuleGroupToCEL(entityRule("null", ""))).toBe("entities.size() == 0");
		expect(convertRuleGroupToCEL(entityRule("notNull", ""))).toBe("entities.size() > 0");
	});

	it("drops a condition with no record picked", () => {
		expect(convertRuleGroupToCEL(entityRule("=", ""))).toBe("");
	});
});