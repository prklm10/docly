import { Link, NavLink, Outlet } from "react-router-dom";
import { UploadCloudIcon, FolderIcon, ChatIcon } from "./Icons";
import { ToastProvider } from "./Toast";

/**
 * Shared app shell: a persistent sidebar (brand + nav) and the routed page
 * content. ToastProvider is mounted here once so any page can call
 * useToast() for confirmation/error feedback.
 */
export default function Layout() {
  return (
    <ToastProvider>
      <div className="app-shell">
        <aside className="app-sidebar">
          <Link to="/" className="app-brand">
            <span className="app-brand-mark">
              <FolderIcon size={18} />
            </span>
            Docly
          </Link>
          <nav className="app-nav">
            <NavLink to="/" end className={({ isActive }) => (isActive ? "active" : "")}>
              <UploadCloudIcon size={18} />
              <span>Upload</span>
            </NavLink>
            <NavLink to="/documents" className={({ isActive }) => (isActive ? "active" : "")}>
              <FolderIcon size={18} />
              <span>Documents</span>
            </NavLink>
            <NavLink to="/ask" className={({ isActive }) => (isActive ? "active" : "")}>
              <ChatIcon size={18} />
              <span>Ask</span>
            </NavLink>
          </nav>
        </aside>
        <main className="app-main">
          <div className="app-main-inner">
            <Outlet />
          </div>
        </main>
      </div>
    </ToastProvider>
  );
}
