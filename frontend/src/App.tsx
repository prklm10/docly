import { BrowserRouter, Routes, Route } from "react-router-dom";
import Layout from "./components/Layout";
import Upload from "./pages/Upload";
import Review from "./pages/Review";
import Table from "./pages/Table";
import Ask from "./pages/Ask";

function NotFound() {
  return <p>Page not found.</p>;
}

export default function App() {
  return (
    <BrowserRouter>
      <Routes>
        <Route element={<Layout />}>
          <Route path="/" element={<Upload />} />
          <Route path="/documents/:id" element={<Review />} />
          <Route path="/documents" element={<Table />} />
          <Route path="/ask" element={<Ask />} />
          <Route path="*" element={<NotFound />} />
        </Route>
      </Routes>
    </BrowserRouter>
  );
}
