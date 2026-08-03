# Sample documents

Three ready-to-upload `.txt` files for trying out the app without hunting for real documents. Each covers a different "shape" the field-extraction step will handle differently.

## invoice-acme.txt
Try uploading, then on the Review page check the extracted fields look like vendor/invoice number/amount/due date.

Example questions to ask on the Ask page:
- "What is the total amount due on the Acme invoice?"
- "When is the invoice due?"
- "What's the payment method?"

## resume-jane-doe.txt
Example questions:
- "How many years of experience does Jane Doe have?"
- "What companies has this candidate worked at?"
- "What certifications does she have?"

## contract-service-agreement.txt
Example questions:
- "What is the monthly retainer fee in the services agreement?"
- "How much notice is required to terminate for convenience?"
- "What state's law governs this contract?"

## Trying the "no relevant documents" path
After uploading these three, ask something unrelated to all of them, e.g.:
- "What is the capital of France?"
- "What's the weather like tomorrow?"

This should hit the app's explicit "no relevant documents found" response rather than a fabricated answer — that's the grounding-check defense working as designed.
