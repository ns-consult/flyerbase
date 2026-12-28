# Let agents count and add up documents

An agent that is asked how many orders are open has to read all of them, page by page. That is slow, costs tokens, and models count badly.

The data tools over MCP get one more, `data_aggregate`: with `{"collection": "orders", "where": [{"field": "status", "op": "==", "value": "open"}], "count": true, "sum": ["total"], "average": ["total"]}` it answers with `{"count": 12, "sum": {"total": 480}, "average": {"total": 40}}`. It sees every write that was committed before the call, like the other tools, and is marked as one that only reads.

At least one of the three is needed, and five numbers at most. An average of nothing is `null`. A sum or an average looks only at documents that have the field, and so does the count beside it, which the tool's description says, so that a model doesn't misread it.

The Data API decides with the caller's own token, so an agent counts only what its person may see. What it refuses arrives as a tool error with its words. A missing collection, an empty or double field, and an unknown entry are errors before anything is sent. The other tools stay as they are.
