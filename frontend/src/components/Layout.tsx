import { Link, Outlet } from "react-router-dom";

/**
 * Shared page shell: a small nav bar plus the routed page content.
 *
 * The "Documents" and "Ask" links point at routes U9 will implement (Table
 * and Ask pages). They're wired up now so U9 only has to add the matching
 * <Route> elements in App.tsx -- until then, App.tsx's catch-all route
 * renders a lightweight "not built yet" placeholder for them.
 */
export default function Layout() {
  return (
    <div className="app-shell">
      <nav className="app-nav">
        <Link to="/">Upload</Link>
        <Link to="/documents">Documents</Link>
        <Link to="/ask">Ask</Link>
      </nav>
      <Outlet />
    </div>
  );
}
