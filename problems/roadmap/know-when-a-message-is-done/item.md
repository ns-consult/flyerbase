# Know when a push message is done

Whoever sends a push message can find out whether its delivery is finished. Today an empty list of receipts can mean that nobody has a device, or that the delivery hasn't begun.

The answer about a message's receipts also says whether the message is finished and how many devices it was for. Finished means that each of those devices has its receipt, delivered or not. A message to somebody without any device is finished with none, and a device that is unregistered before its turn doesn't count. The Go SDK gives a program the same, and can wait until a message is finished or the program gives up.

The receipts themselves stay as they are, and programs that read only them go on working. An id that no message has is never called finished. For a message from before this exists, the answer is that it isn't known.

If a worker stops in the middle and another one takes over, the message still finishes, and isn't called finished before the last device has its receipt.
