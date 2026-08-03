import { BrowserRouter, Routes, Route } from "react-router-dom";
import Layout from "./components/Layout";
import Upload from "./pages/Upload";
import Review from "./pages/Review";

/**
 * Placeholder for routes U9 owns (Table at /documents, Ask at /ask). Kept
 * minimal on purpose -- U7 explicitly should not build those pages, this
 * just avoids a dead "no route matched" experience for the nav links above
 * in the meantime.
 */
function ComingSoon({ label }: { label: string }) {
  return <p>{label} page is not built yet.</p>;
}

export default function App() {
  return (
    <BrowserRouter>
      <Routes>
        <Route element={<Layout />}>
          <Route path="/" element={<Upload />} />
          <Route path="/documents/:id" element={<Review />} />
          <Route
            path="/documents"
            element={<ComingSoon label="Documents table" />}
          />
          <Route path="/ask" element={<ComingSoon label="Ask" />} />
          <Route path="*" element={<ComingSoon label="Page" />} />
        </Route>
      </Routes>
    </BrowserRouter>
  );
}
