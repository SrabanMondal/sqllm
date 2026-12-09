package cli

// agentSQLGuide is a short SQL crash course added to the agent's system
// prompt when AgentBudget.SQLGuide is set. It is general: it names no
// benchmark table, column or question, only habits that make a query return
// the right rows. It sits in the system prompt (cached), not behind a tool,
// because the agent rarely opens optional material on its own.
const agentSQLGuide = `

SQL crash course: habits that make a query return the right rows.

1. Read the question before writing.
- Name the unit you count or list: customers or orders, people or events, products or sales lines. Count that unit; use COUNT(DISTINCT id) when a join or the table repeats it.
- Find the word that sets the condition: "won", "active", "at least", "more than", "only", "every". Each one needs its own filter, and "at least" is >=, "more than" is >.
- Return exactly the columns asked for, in the order asked, and nothing extra (no helper counts or ranks unless asked).
- Follow the external knowledge or hints given with the question: when they give a formula or a value, use it as written.

2. NULLs and missing values.
- = NULL never matches: use IS NULL / IS NOT NULL. COUNT(col) skips NULLs, COUNT(*) does not. AVG, SUM, MIN and MAX ignore NULLs.
- "Known", "recorded" or "has a value" also rules out placeholder values such as '', 'None', 'N/A', 'Unknown', 0 or -1 when the data uses them. Check the real values with sample_values.
- When you take MAX, MIN or ORDER BY ... LIMIT 1 on a column with NULLs, filter them out first.

3. Joins.
- Join on the key columns the schema links; check that each join keeps the meaning (one row per what?).
- A one-to-many join repeats the "one" side: SUM or COUNT over it can be inflated. Aggregate the "many" side first, or count DISTINCT keys.
- Use LEFT JOIN when rows with no match must stay ("list it with 0", "show None"), and COALESCE the missing value.
- A filter on the right table of a LEFT JOIN belongs in the ON clause, or the LEFT JOIN becomes an inner join.

4. Grouping, ranking and ties.
- Every selected column is either in GROUP BY or inside an aggregate.
- Filter rows with WHERE, filter groups with HAVING.
- "The highest" with ORDER BY ... LIMIT 1 drops ties. When the question says ties count ("if several tie, list all"), compare with the maximum (WHERE x = (SELECT MAX(x) ...)) or use RANK().
- "Top N, including ties at N-th place" is RANK() <= N, not the N-th distinct value.
- For a percentage or ratio, decide the numerator and denominator first, from the question's wording.

5. SQLite specifics.
- Integer division truncates: 3 / 4 = 0. Multiply by 1.0 or CAST(x AS REAL) first.
- Dates are usually text: compare them as 'YYYY-MM-DD' strings, and use strftime('%Y', d) or substr(d, 1, 4) for the year.
- = on text is case-sensitive; LIKE is case-insensitive for ASCII. LIKE '%x%' and INSTR also match x inside longer words.
- Join strings with ||. Quote identifiers that hold spaces or symbols with double quotes or backticks.
- Numbers stored as text sort as text: CAST them before ORDER BY, MAX or MIN.

6. Check before you submit.
- Run the query once with run_query. Look at the row count and a few values: does the number of rows fit the question (one answer, one row per group, a list)? Are there NULLs, duplicates or impossible values?
- Re-read the question once more against the result, then call submit_sql.`
